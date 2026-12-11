package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"hsoj/internal/judge"
	"hsoj/internal/platform/config"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
	teamModel "hsoj/internal/team"
)

func TestSQLContestBatchUploadProgressAndIsolatedResults(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "contest-batch-fixture-a", JWTRefreshSecret: "contest-batch-fixture-r"})
	closeFixture(t, s)
	// Request ingress stages the archive before a worker parses it. Keep the
	// staged bytes in an isolated in-memory store and satisfy the availability
	// guard without making any Redis calls from this test.
	batchInputs, err := storage.New("", "", "", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.contestBatchInputs = batchInputs
	s.redis = redis.NewClient(&redis.Options{Network: "unix", Addr: t.TempDir() + "/unused.sock"})
	t.Cleanup(func() { _ = s.redis.Close() })

	ownerID, _ := fixUser(t, s, uuid.NewString()+"@example.test")
	viewerID, viewerToken := fixUser(t, s, uuid.NewString()+"@example.test")
	viewOnlyID, viewOnlyToken := fixUser(t, s, uuid.NewString()+"@example.test")
	editorID, editorToken := fixUser(t, s, uuid.NewString()+"@example.test")
	_, outsiderToken := fixUser(t, s, uuid.NewString()+"@example.test")
	adminID, adminToken := fixUser(t, s, uuid.NewString()+"@example.test")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}

	problemIDs := map[string]uuid.UUID{}
	problemSlugs := map[string]string{}
	for _, label := range []string{"A", "B"} {
		slug := "contest-batch-" + strings.ToLower(label) + "-" + uuid.NewString()[:8]
		created, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
			Slug: slug, Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Batch task " + label}},
			TypeCode: "traditional", Languages: []problem.ProblemLanguage{{Language: "cpp", Version: "17"}},
			Grants: testProblemGrants(false, uuid.Nil), TimeLimitMS: 1000, MemoryLimitKB: 262144,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := publishStatement(s.problemService, ownerID, slug, created.CurrentRevision.ID, "publish batch fixture"); err != nil {
			t.Fatal(err)
		}
		publishTestdataFixture(t, s, ownerID, slug, "traditional", []problem.DraftGroup{{
			Name: "Default", ScoringType: "sum", Score: 100,
			Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"}}},
		}})
		problemIDs[slug] = created.ID
		problemSlugs[label] = slug
	}

	now := time.Now().UTC()
	contest, err := s.teamService.CreateContest(ownerID, teamModel.ContestInput{
		Name: "Batch upload fixture " + uuid.NewString()[:8], StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
		Format: teamModel.FormatFullyOpen,
		Problems: []teamModel.ContestProblem{
			{Label: "A", ProblemSlug: problemSlugs["A"], Points: 100},
			{Label: "B", ProblemSlug: problemSlugs["B"], Points: 100},
		},
		AuthorizedProblemIDs: problemIDs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.teamService.BatchContestGrants(ownerID, contest.ID, teamModel.ContestACLChange{
		ExpectedRevision: 1, Subjects: []teamModel.ContestGrantSubject{{Kind: "user", ID: viewerID}},
		Permissions: []string{"view", "batch_test"}, Effect: "allow", Reason: "grant batch viewer access",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.teamService.BatchContestGrants(ownerID, contest.ID, teamModel.ContestACLChange{
		ExpectedRevision: 2, Subjects: []teamModel.ContestGrantSubject{{Kind: "user", ID: editorID}},
		Permissions: []string{"edit"}, Effect: "allow", Reason: "grant contest manager access",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.teamService.BatchContestGrants(ownerID, contest.ID, teamModel.ContestACLChange{
		ExpectedRevision: 3, Subjects: []teamModel.ContestGrantSubject{{Kind: "user", ID: editorID}},
		Permissions: []string{"batch_test"}, Effect: "deny", Reason: "deny manager batch creation",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.teamService.BatchContestGrants(ownerID, contest.ID, teamModel.ContestACLChange{
		ExpectedRevision: 4, Subjects: []teamModel.ContestGrantSubject{{Kind: "user", ID: viewOnlyID}},
		Permissions: []string{"view"}, Effect: "allow", Reason: "grant view-only batch fixture access",
	}); err != nil {
		t.Fatal(err)
	}

	base := "/contests/" + contest.ID.String()
	if forbidden := doJSON(t, s, http.MethodGet, base+"/batches", outsiderToken, ""); forbidden.Code != http.StatusForbidden && forbidden.Code != http.StatusNotFound {
		t.Fatalf("unrelated account can list batches: %d %s", forbidden.Code, forbidden.Body.String())
	}
	if denied := doJSON(t, s, http.MethodGet, base+"/batches", viewOnlyToken, ""); denied.Code != http.StatusForbidden {
		t.Fatalf("view-only contest viewer can list batches: %d %s", denied.Code, denied.Body.String())
	}
	var contestView struct {
		Data struct {
			Permissions teamModel.ContestAccess `json:"permissions"`
		} `json:"data"`
	}
	response := doJSON(t, s, http.MethodGet, base, viewerToken, "")
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &contestView) != nil || !contestView.Data.Permissions.BatchTest {
		t.Fatalf("explicit batch-test viewer grant is not effective: %d %s", response.Code, response.Body.String())
	}
	if _, err := s.teamService.ContestBatchTarget(editorID, contest.ID, now); err == nil {
		t.Fatal("manager with explicit batch-test deny may create a batch")
	}

	beforeBoard := doJSON(t, s, http.MethodGet, base+"/scoreboard", viewerToken, "")
	if beforeBoard.Code != http.StatusOK {
		t.Fatalf("scoreboard before batch: %d %s", beforeBoard.Code, beforeBoard.Body.String())
	}
	largeSources := make(map[string]string, 3)
	random := rand.New(rand.NewSource(41827))
	var expectedRawSource []byte
	for _, name := range []string{"round/Alice/A.cpp"} {
		content := make([]byte, 1<<20)
		if _, err := random.Read(content); err != nil {
			t.Fatal(err)
		}
		expectedRawSource = append([]byte(nil), content...)
		largeSources[name] = string(content)
	}
	oversized := make([]byte, (1<<20)+1)
	if _, err := random.Read(oversized); err != nil {
		t.Fatal(err)
	}
	largeSources["round/Alice/B/B.cpp"] = string(oversized)
	largeSources["round/Bob/B/B.cpp"] = ""
	for i := 0; i < 205; i++ {
		largeSources[fmt.Sprintf("extras/file-%03d.txt", i)] = "ignored extra"
	}
	zipBytes := contestBatchZIP(t, largeSources)
	if len(zipBytes) <= 2<<20 {
		t.Fatalf("large multipart regression fixture is only %d bytes", len(zipBytes))
	}
	var unpublishedBefore int
	if err := s.stateStore.DB.QueryRow(`SELECT count(*) FROM judge.outbox WHERE deleted_at IS NULL AND data->>'publishedAt' IS NULL AND data->>'terminatedAt' IS NULL`).Scan(&unpublishedBefore); err != nil {
		t.Fatal(err)
	}
	queued := postContestBatch(t, s, base+"/batches", viewerToken, zipBytes)
	if queued.Code != http.StatusAccepted {
		t.Fatalf("batch upload: %d %s", queued.Code, queued.Body.String())
	}
	var batchEnvelope struct {
		Data judge.ContestBatchView `json:"data"`
	}
	if err := json.Unmarshal(queued.Body.Bytes(), &batchEnvelope); err != nil {
		t.Fatal(err)
	}
	batch := batchEnvelope.Data
	if batch.ID == uuid.Nil || batch.ContestID != contest.ID || batch.Status != "preparing" || batch.Preparation == nil || batch.Preparation.Phase != "waiting" || batch.TotalContestants != 0 || batch.TotalSolutions != 0 || batch.SkippedCount != 0 {
		t.Fatalf("unexpected durable receipt: %+v", batch)
	}
	var initialSubmissions int
	if err := s.stateStore.DB.QueryRow(`SELECT count(*) FROM judge.submissions WHERE data->'submission'->>'batchId'=$1`, batch.ID.String()).Scan(&initialSubmissions); err != nil || initialSubmissions != 0 {
		t.Fatalf("receipt created child submissions before preparation (count=%d, err=%v)", initialSubmissions, err)
	}
	var initialJobs int
	if err := s.stateStore.DB.QueryRow(`SELECT count(*) FROM judge.outbox WHERE data->>'batchId'=$1 AND data->'job'->>'submission_id' IS NOT NULL AND deleted_at IS NULL`, batch.ID.String()).Scan(&initialJobs); err != nil || initialJobs != 0 {
		t.Fatalf("receipt created judge jobs before preparation (count=%d, err=%v)", initialJobs, err)
	}

	list := doJSON(t, s, http.MethodGet, base+"/batches", viewerToken, "")
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), batch.ID.String()) {
		t.Fatalf("created batch missing from collection: %d %s", list.Code, list.Body.String())
	}
	var managerList struct {
		Data struct {
			Items []struct {
				ID        uuid.UUID `json:"id"`
				OwnerName string    `json:"ownerName"`
			} `json:"items"`
			Total    int `json:"total"`
			Page     int `json:"page"`
			PageSize int `json:"pageSize"`
		} `json:"data"`
	}
	managerListResponse := doJSON(t, s, http.MethodGet, base+"/batches?page=1&pageSize=1", editorToken, "")
	if managerListResponse.Code != http.StatusOK || json.Unmarshal(managerListResponse.Body.Bytes(), &managerList) != nil || managerList.Data.Total != 1 || managerList.Data.Page != 1 || managerList.Data.PageSize != 1 || len(managerList.Data.Items) != 1 || managerList.Data.Items[0].ID != batch.ID || managerList.Data.Items[0].OwnerName == "" {
		t.Fatalf("manager did not list another owner's run with pagination/owner identity: %d %s", managerListResponse.Code, managerListResponse.Body.String())
	}
	managerDetail := doJSON(t, s, http.MethodGet, fmt.Sprintf("%s/batches/%s", base, batch.ID), editorToken, "")
	if managerDetail.Code != http.StatusOK {
		t.Fatalf("manager could not read another owner's run: %d %s", managerDetail.Code, managerDetail.Body.String())
	}
	var persistedReceipt struct {
		Data judge.ContestBatchView `json:"data"`
	}
	if managerDetail.Code != http.StatusOK || json.Unmarshal(managerDetail.Body.Bytes(), &persistedReceipt) != nil || persistedReceipt.Data.ID != batch.ID || persistedReceipt.Data.Status != "preparing" {
		t.Fatalf("preparing receipt was not immediately persisted and readable: %d %s", managerDetail.Code, managerDetail.Body.String())
	}
	prepareNextContestBatch(t, s, batch.ID)
	prepared := doJSON(t, s, http.MethodGet, fmt.Sprintf("%s/batches/%s", base, batch.ID), viewerToken, "")
	if prepared.Code != http.StatusOK || json.Unmarshal(prepared.Body.Bytes(), &persistedReceipt) != nil {
		t.Fatalf("prepared batch detail: %d %s", prepared.Code, prepared.Body.String())
	}
	batch = persistedReceipt.Data
	if batch.Status != "queued" || batch.TotalContestants != 2 || batch.RemainingContestants != 2 || batch.TotalSolutions != 2 || batch.RemainingSolutions != 2 || batch.TotalProblems != 2 || batch.RemainingProblems != 2 || batch.SkippedCount != 206 {
		t.Fatalf("unexpected post-preparation progress: %+v", batch)
	}
	if len(batch.ProblemLabels) != 2 || batch.ProblemLabels[0] != "A" || batch.ProblemLabels[1] != "B" {
		t.Fatalf("batch did not retain ordered contest labels: %v", batch.ProblemLabels)
	}
	if batch.Name != contest.Name {
		t.Fatalf("default batch name = %q, want %q", batch.Name, contest.Name)
	}
	if listRes := doJSON(t, s, http.MethodGet, base+"/batches", viewerToken, ""); listRes.Code != http.StatusOK || !strings.Contains(listRes.Body.String(), `"name":"`+contest.Name+`"`) {
		t.Fatalf("batch list missing default contest name: %d %s", listRes.Code, listRes.Body.String())
	}
	if renamedBad := doJSON(t, s, http.MethodPatch, fmt.Sprintf("%s/batches/%s", base, batch.ID), viewerToken, `{"name":"`+strings.Repeat("x", 121)+`"}`); renamedBad.Code != http.StatusBadRequest {
		t.Fatalf("overlong batch name accepted: %d %s", renamedBad.Code, renamedBad.Body.String())
	}
	if renamedCtrl := doJSON(t, s, http.MethodPatch, fmt.Sprintf("%s/batches/%s", base, batch.ID), viewerToken, `{"name":"line1\nline2"}`); renamedCtrl.Code != http.StatusBadRequest {
		t.Fatalf("control-char batch name accepted: %d %s", renamedCtrl.Code, renamedCtrl.Body.String())
	}
	if deniedRename := doJSON(t, s, http.MethodPatch, fmt.Sprintf("%s/batches/%s", base, batch.ID), viewOnlyToken, `{"name":"No perm"}`); deniedRename.Code != http.StatusForbidden {
		t.Fatalf("view-only user renamed batch: %d %s", deniedRename.Code, deniedRename.Body.String())
	}
	const ownerBatchName = "Day 1 Preliminary Batch"
	renamedOwner := doJSON(t, s, http.MethodPatch, fmt.Sprintf("%s/batches/%s", base, batch.ID), viewerToken, fmt.Sprintf(`{"name":"  %s  "}`, ownerBatchName))
	var renamedEnvelope struct {
		Data judge.ContestBatchView `json:"data"`
	}
	if renamedOwner.Code != http.StatusOK || json.Unmarshal(renamedOwner.Body.Bytes(), &renamedEnvelope) != nil || renamedEnvelope.Data.Name != ownerBatchName {
		t.Fatalf("owner rename batch failed: %d %s", renamedOwner.Code, renamedOwner.Body.String())
	}
	adminBatchesFiltered := doJSON(t, s, http.MethodGet, "/admin/submissions/batches?q="+url.QueryEscape(ownerBatchName), adminToken, "")
	if adminBatchesFiltered.Code != http.StatusOK || !strings.Contains(adminBatchesFiltered.Body.String(), `"name":"`+ownerBatchName+`"`) || !strings.Contains(adminBatchesFiltered.Body.String(), `"contestTitle":"`+contest.Name+`"`) {
		t.Fatalf("admin batch list did not filter/return renamed batch: %d %s", adminBatchesFiltered.Code, adminBatchesFiltered.Body.String())
	}
	adminBatchDetail := doJSON(t, s, http.MethodGet, fmt.Sprintf("/admin/submissions/batches/%s", batch.ID), adminToken, "")
	if adminBatchDetail.Code != http.StatusOK || !strings.Contains(adminBatchDetail.Body.String(), `"name":"`+ownerBatchName+`"`) || !strings.Contains(adminBatchDetail.Body.String(), `"contestTitle":"`+contest.Name+`"`) {
		t.Fatalf("admin batch detail missing renamed batch name: %d %s", adminBatchDetail.Code, adminBatchDetail.Body.String())
	}
	const managerBatchName = "Manager Updated Batch"
	renamedManager := doJSON(t, s, http.MethodPatch, fmt.Sprintf("%s/batches/%s", base, batch.ID), editorToken, fmt.Sprintf(`{"name":"%s"}`, managerBatchName))
	if renamedManager.Code != http.StatusOK || json.Unmarshal(renamedManager.Body.Bytes(), &renamedEnvelope) != nil || renamedEnvelope.Data.Name != managerBatchName {
		t.Fatalf("manager rename batch failed: %d %s", renamedManager.Code, renamedManager.Body.String())
	}
	clearedRename := doJSON(t, s, http.MethodPatch, fmt.Sprintf("%s/batches/%s", base, batch.ID), viewerToken, `{"name":"   "}`)
	if clearedRename.Code != http.StatusOK || json.Unmarshal(clearedRename.Body.Bytes(), &renamedEnvelope) != nil || renamedEnvelope.Data.Name != contest.Name {
		t.Fatalf("clearing batch name did not restore contest default %q: %d %s", contest.Name, clearedRename.Code, clearedRename.Body.String())
	}
	if denied := doJSON(t, s, http.MethodPost, base+"/batches", editorToken, "{}"); denied.Code != http.StatusForbidden {
		t.Fatalf("manager with batch-test deny created a batch: %d %s", denied.Code, denied.Body.String())
	}
	managerStats := doJSON(t, s, http.MethodGet, base+"/statistics?batchId="+batch.ID.String(), editorToken, "")
	if managerStats.Code != http.StatusOK {
		t.Fatalf("manager could not read another owner's batch statistics: %d %s", managerStats.Code, managerStats.Body.String())
	}
	otherContest, err := s.teamService.CreateContest(ownerID, teamModel.ContestInput{
		Name: "Other batch scope fixture " + uuid.NewString()[:8], StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
		Format:               teamModel.FormatFullyOpen,
		Problems:             []teamModel.ContestProblem{{Label: "A", ProblemSlug: problemSlugs["A"], Points: 100}},
		AuthorizedProblemIDs: problemIDs,
	})
	if err != nil {
		t.Fatal(err)
	}
	otherBatchID := uuid.New()
	if _, err := s.stateStore.DB.Exec(`INSERT INTO judge.contest_batches(id,contest_id,owner_id,created_at,status,total_solutions,total_contestants,total_problems,skipped_count,problem_labels) VALUES($1,$2,$3,$4,'done',0,0,0,0,'[]'::jsonb)`, otherBatchID, otherContest.ID.String(), viewerID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.judgeService.ContestBatch(context.Background(), editorID, contest.ID, otherBatchID, true, judge.BatchReadOptions{}); err != judge.ErrSubmissionNotFound {
		t.Fatalf("manager batch SQL scope crossed into another contest: %v", err)
	}
	logPath := fmt.Sprintf("%s/batches/%s?view=logs", base, batch.ID)
	readLogs := func(path string) judge.ContestBatchView {
		t.Helper()
		res := doJSON(t, s, http.MethodGet, path, viewerToken, "")
		var v struct {
			Data judge.ContestBatchView `json:"data"`
		}
		if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &v) != nil || v.Data.LogPage == nil {
			t.Fatalf("log read: %s %d %s", path, res.Code, res.Body.String())
		}
		return v.Data
	}
	firstPage := readLogs(logPath)
	snapshot := firstPage.LogPage.Snapshot
	if len(firstPage.Logs) != 20 || firstPage.LogPage.Total != 206 || firstPage.LogPage.PageSize != 20 || firstPage.Logs[0].Cursor != snapshot {
		t.Fatalf("default log page: %+v", firstPage.LogPage)
	}
	var secondPageCursor int64
	for _, size := range []int{20, 50, 100, 200} {
		seen := 0
		var prev int64
		for n := 1; seen < 206; n++ {
			v := readLogs(fmt.Sprintf("%s&page=%d&pageSize=%d&snapshot=%d", logPath, n, size, snapshot))
			if len(v.Logs) != min(size, 206-seen) || v.LogPage.Page != n || v.LogPage.PageSize != size || v.LogPage.Total != 206 {
				t.Fatalf("unexpected page %d of size %d: %+v", n, size, v.LogPage)
			}
			if n == 2 && size == 20 {
				secondPageCursor = v.Logs[0].Cursor
			}
			for _, row := range v.Logs {
				if row.Kind != "skipped" || row.Path == "" || row.Reason == "" || row.SubmissionID != nil || (seen > 0 && row.Cursor >= prev) {
					t.Fatalf("unexpected skip log %v after %d", row, prev)
				}
				prev = row.Cursor
				seen++
			}
		}
	}
	for _, bad := range []string{"&pageSize=21", "&pageSize=0", "&pageSize=201", "&page=0", "&snapshot=-1"} {
		if res := doJSON(t, s, http.MethodGet, logPath+bad, viewerToken, ""); res.Code != http.StatusBadRequest {
			t.Fatalf("accepted invalid log query %s: %d", bad, res.Code)
		}
	}
	if v := readLogs(logPath + "&page=999999999"); len(v.Logs) != 0 || v.LogPage.Total != 206 {
		t.Fatal("out-of-range page should be empty")
	}
	detail := doJSON(t, s, http.MethodGet, fmt.Sprintf("%s/batches/%s", base, batch.ID), viewerToken, "")
	if detail.Code != http.StatusOK || !strings.Contains(detail.Body.String(), `"remainingSolutions":2`) {
		t.Fatalf("initial progress detail: %d %s", detail.Code, detail.Body.String())
	}

	var submissions int
	if err := s.stateStore.DB.QueryRow(`SELECT count(*) FROM judge.submissions WHERE data->'submission'->>'batchId'=$1`, batch.ID.String()).Scan(&submissions); err != nil {
		t.Fatal(err)
	}
	if submissions != 2 {
		t.Fatalf("batch created %d canonical child submissions; want 2", submissions)
	}
	var childID uuid.UUID
	var childData []byte
	if err := s.stateStore.DB.QueryRow(`SELECT id,data FROM judge.submissions WHERE data->'submission'->>'batchId'=$1 ORDER BY id LIMIT 1`, batch.ID.String()).Scan(&childID, &childData); err != nil {
		t.Fatal(err)
	}
	var child struct {
		Submission struct {
			BatchID         uuid.UUID `json:"batchId"`
			BatchContestant string    `json:"batchContestant"`
			ContestID       uuid.UUID `json:"contestId"`
		} `json:"submission"`
	}
	if err := json.Unmarshal(childData, &child); err != nil || child.Submission.BatchID != batch.ID || child.Submission.ContestID != uuid.Nil {
		t.Fatalf("batch child is not canonical/private: data=%s err=%v", childData, err)
	}
	var wantContestant string
	if err := s.stateStore.DB.QueryRow(`SELECT contestant FROM judge.contest_batch_entries WHERE submission_id=$1`, childID).Scan(&wantContestant); err != nil {
		t.Fatal(err)
	}
	if child.Submission.BatchContestant != wantContestant {
		t.Fatalf("persisted batchContestant = %q, want %q", child.Submission.BatchContestant, wantContestant)
	}
	adminChildDetail := doJSON(t, s, http.MethodGet, "/submissions/"+childID.String(), adminToken, "")
	var childEnvelope struct {
		Data struct {
			BatchContestant string `json:"batchContestant"`
		} `json:"data"`
	}
	if adminChildDetail.Code != http.StatusOK || json.Unmarshal(adminChildDetail.Body.Bytes(), &childEnvelope) != nil || childEnvelope.Data.BatchContestant != wantContestant {
		t.Fatalf("admin child submission detail missing batchContestant: %d %s", adminChildDetail.Code, adminChildDetail.Body.String())
	}
	// Strip batchContestant from persisted JSONB to verify PostgreSQL backfill for historical batches.
	if _, err := s.stateStore.DB.Exec(`UPDATE judge.submissions SET data = jsonb_set(data, '{submission}', (data->'submission') - 'batchContestant') WHERE id=$1`, childID.String()); err != nil {
		t.Fatal(err)
	}
	backfilledDetail := doJSON(t, s, http.MethodGet, "/submissions/"+childID.String(), adminToken, "")
	childEnvelope.Data.BatchContestant = ""
	if backfilledDetail.Code != http.StatusOK || json.Unmarshal(backfilledDetail.Body.Bytes(), &childEnvelope) != nil || childEnvelope.Data.BatchContestant != wantContestant {
		t.Fatalf("historical batch child submission backfill failed: %d %s", backfilledDetail.Code, backfilledDetail.Body.String())
	}
	var sourceData []byte
	if err := s.stateStore.DB.QueryRow(`SELECT s.data FROM judge.submissions s JOIN judge.contest_batch_entries e ON e.submission_id::text=s.id WHERE e.batch_id=$1 AND e.label='A'`, batch.ID.String()).Scan(&sourceData); err != nil {
		t.Fatal(err)
	}
	var persistedSource struct {
		SourceBytes string `json:"sourceBytes"`
	}
	if err := json.Unmarshal(sourceData, &persistedSource); err != nil {
		t.Fatal(err)
	}
	restoredSource, err := base64.StdEncoding.DecodeString(persistedSource.SourceBytes)
	if err != nil || !bytes.Equal(restoredSource, expectedRawSource) {
		t.Fatalf("arbitrary source bytes were not preserved exactly: decoded=%d expected=%d err=%v", len(restoredSource), len(expectedRawSource), err)
	}
	childDetail := doJSON(t, s, http.MethodGet, "/submissions/"+childID.String(), viewerToken, "")
	if childDetail.Code != http.StatusOK {
		t.Fatalf("authorized batch owner could not read child submission detail: %d %s", childDetail.Code, childDetail.Body.String())
	}
	managerChildDetail := doJSON(t, s, http.MethodGet, "/submissions/"+childID.String(), editorToken, "")
	if managerChildDetail.Code != http.StatusOK {
		t.Fatalf("contest manager could not read child submission detail: %d %s", managerChildDetail.Code, managerChildDetail.Body.String())
	}
	if denied := doJSON(t, s, http.MethodGet, "/submissions/"+childID.String(), outsiderToken, ""); denied.Code != http.StatusForbidden {
		t.Fatalf("outsider accessed batch child detail: %d %s", denied.Code, denied.Body.String())
	}
	if denied := doJSON(t, s, http.MethodGet, "/submissions/"+childID.String(), viewOnlyToken, ""); denied.Code != http.StatusForbidden {
		t.Fatalf("view-only user without batch permission accessed batch child detail: %d %s", denied.Code, denied.Body.String())
	}
	// Entries remain queued (not prematurely running) until worker progress starts.
	if len(batch.Entries) != 2 || batch.Entries[0].SubmissionID == nil || batch.Entries[0].Status != "queued" {
		t.Fatalf("prepared batch entries missing submissionId or queued status: %+v", batch.Entries)
	}
	var ownerName string
	if err := s.stateStore.DB.QueryRow(`SELECT display_name FROM auth.users WHERE id=$1`, viewerID).Scan(&ownerName); err != nil {
		t.Fatal(err)
	}
	createdFrom := url.QueryEscape(batch.CreatedAt.Add(-time.Minute).Format(time.RFC3339Nano))
	createdBefore := url.QueryEscape(batch.CreatedAt.Add(time.Minute).Format(time.RFC3339Nano))
	adminList := doJSON(t, s, http.MethodGet, "/admin/submissions/batches?q="+batch.ID.String()+"&user="+url.QueryEscape(ownerName)+"&status=queued&createdFrom="+createdFrom+"&createdBefore="+createdBefore, adminToken, "")
	if adminList.Code != http.StatusOK || !strings.Contains(adminList.Body.String(), batch.ID.String()) || !strings.Contains(adminList.Body.String(), `"total":1`) {
		t.Fatalf("platform administrator cannot find grouped batch: %d %s", adminList.Code, adminList.Body.String())
	}
	if denied := doJSON(t, s, http.MethodGet, "/admin/submissions/batches", viewerToken, ""); denied.Code != http.StatusForbidden {
		t.Fatalf("non-admin can access grouped batch administration: %d %s", denied.Code, denied.Body.String())
	}
	grouped := doJSON(t, s, http.MethodGet, "/admin/submissions/batches/"+batch.ID.String(), adminToken, "")
	if grouped.Code != http.StatusOK || !strings.Contains(grouped.Body.String(), childID.String()) || !strings.Contains(grouped.Body.String(), `"problemLabels":["A","B"]`) {
		t.Fatalf("platform administrator cannot inspect grouped child details: %d %s", grouped.Code, grouped.Body.String())
	}
	ordinaryAdminList := doJSON(t, s, http.MethodGet, "/admin/submissions?q="+childID.String(), adminToken, "")
	if ordinaryAdminList.Code != http.StatusOK || strings.Contains(ordinaryAdminList.Body.String(), childID.String()) {
		t.Fatalf("batch child appeared in ordinary administrator submission list: %d %s", ordinaryAdminList.Code, ordinaryAdminList.Body.String())
	}
	var queuedJobs int
	if err := s.stateStore.DB.QueryRow(`SELECT count(*) FROM judge.outbox WHERE data->>'batchId'=$1 AND data->'job'->>'submission_id' IS NOT NULL AND COALESCE(data->>'sample','false')='false' AND deleted_at IS NULL`, batch.ID.String()).Scan(&queuedJobs); err != nil {
		t.Fatal(err)
	}
	if queuedJobs != 2 {
		t.Fatalf("expected two durable judge jobs after skipping the oversized source, got %d", queuedJobs)
	}
	var dispatched []judge.Job
	if err := s.judgeService.DispatchJobs(context.Background(), func(_ context.Context, jobs []judge.Job) error {
		dispatched = append(dispatched, jobs...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(dispatched) != unpublishedBefore+2 {
		t.Fatalf("dispatch published %d jobs with %d preexisting pending; want two batch children", len(dispatched), unpublishedBefore)
	}
	var emptySourceJobs int
	emptyRows, err := s.stateStore.DB.Query(`SELECT data FROM judge.outbox WHERE data->>'batchId'=$1 AND deleted_at IS NULL`, batch.ID.String())
	if err != nil {
		t.Fatal(err)
	}
	for emptyRows.Next() {
		var raw []byte
		if err := emptyRows.Scan(&raw); err != nil {
			emptyRows.Close()
			t.Fatal(err)
		}
		var payload struct {
			Sample bool `json:"sample"`
			Job    struct {
				Sources []struct {
					FileID string `json:"file_id"`
				} `json:"sources"`
				Files []struct {
					ID    string `json:"id"`
					Kind  string `json:"kind"`
					Bytes int64  `json:"bytes"`
				} `json:"files"`
			} `json:"job"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			emptyRows.Close()
			t.Fatal(err)
		}
		if payload.Sample {
			emptyRows.Close()
			t.Fatalf("batch child was incorrectly queued as an IDE sample job: %s", raw)
		}
		if len(payload.Job.Sources) != 1 {
			emptyRows.Close()
			t.Fatalf("expected one source in batch job: %s", raw)
		}
		for _, file := range payload.Job.Files {
			if file.ID == payload.Job.Sources[0].FileID && file.Bytes == 0 {
				emptySourceJobs++
				if file.Kind != "source" {
					emptyRows.Close()
					t.Fatalf("zero-byte source has unexpected kind %q", file.Kind)
				}
			}
		}
	}
	if err := emptyRows.Err(); err != nil {
		emptyRows.Close()
		t.Fatal(err)
	}
	emptyRows.Close()
	if emptySourceJobs != 1 {
		t.Fatalf("expected one durable job with a zero-byte source FileEntry, got %d", emptySourceJobs)
	}

	// Deliver progress and a worker-shaped result through the production
	// consumer handlers so canonical revision and batch projections advance.
	var jobID string
	var raw []byte
	if err := s.stateStore.DB.QueryRow(`SELECT id,data FROM judge.outbox WHERE data->>'batchId'=$1 AND deleted_at IS NULL ORDER BY id LIMIT 1`, batch.ID.String()).Scan(&jobID, &raw); err != nil {
		t.Fatal(err)
	}
	var queuedJob struct {
		Job struct {
			JobID        string `json:"job_id"`
			SubmissionID string `json:"submission_id"`
			RevisionNo   int    `json:"revision_no"`
			RunID        string `json:"run_id"`
			Attempt      int    `json:"attempt"`
			Tests        []struct {
				CaseID string `json:"case_id"`
			} `json:"tests"`
		} `json:"job"`
	}
	if err := json.Unmarshal(raw, &queuedJob); err != nil {
		t.Fatal(err)
	}
	if queuedJob.Job.JobID != jobID || len(queuedJob.Job.Tests) != 1 {
		t.Fatalf("malformed batch job payload: %s", raw)
	}
	compiling := judge.JobProgress{JobID: jobID, RunID: queuedJob.Job.RunID, Attempt: queuedJob.Job.Attempt, Phase: judge.ProgressCompiling}
	stale := compiling
	stale.RunID = "superseded-run"
	started := judge.JobProgress{JobID: jobID, RunID: queuedJob.Job.RunID, Attempt: queuedJob.Job.Attempt, Phase: judge.ProgressCaseStarted,
		Case: &judge.CaseProgress{CaseID: queuedJob.Job.Tests[0].CaseID, CaseNo: 1}}
	if err := s.handleJudgeProgress(context.Background(), []judge.ProgressUpdate{{Version: "1-0", Event: compiling}, {Version: "1-1", Event: stale}, {Version: "1-2", Event: started}}); err != nil {
		t.Fatal(err)
	}
	active := doJSON(t, s, http.MethodGet, fmt.Sprintf("%s/batches/%s", base, batch.ID), viewerToken, "")
	var activePage struct {
		Data judge.ContestBatchView `json:"data"`
	}
	activeSubID, err := uuid.Parse(queuedJob.Job.SubmissionID)
	if err != nil {
		t.Fatal(err)
	}
	if active.Code != http.StatusOK || json.Unmarshal(active.Body.Bytes(), &activePage) != nil || len(activePage.Data.ActivePrograms) != 1 || activePage.Data.ActivePrograms[0].SubmissionID == nil || *activePage.Data.ActivePrograms[0].SubmissionID != activeSubID {
		t.Fatalf("batch active progress is missing or omitted submissionId for authorized viewer: %d %s", active.Code, active.Body.String())
	}
	// Non-editor batch viewer still respects problem testdata download restrictions.
	previews := doJSON(t, s, http.MethodGet, fmt.Sprintf("/submissions/%s/revisions/%s/cases/%s/previews", queuedJob.Job.SubmissionID, func() string {
		var revID string
		_ = s.stateStore.DB.QueryRow(`SELECT id FROM judge.revisions WHERE parent_id=$1 LIMIT 1`, queuedJob.Job.SubmissionID).Scan(&revID)
		return revID
	}(), queuedJob.Job.Tests[0].CaseID), viewerToken, "")
	var previewReply struct {
		Data struct {
			Artifacts map[string]caseFilePreview `json:"artifacts"`
		} `json:"data"`
	}
	if previews.Code != http.StatusOK || json.Unmarshal(previews.Body.Bytes(), &previewReply) != nil || previewReply.Data.Artifacts == nil {
		t.Fatalf("invalid batch case preview response: %d %s", previews.Code, previews.Body.String())
	}
	for _, file := range previewReply.Data.Artifacts {
		if file.Status != "forbidden" || file.Preview != nil || file.Downloadable {
			t.Fatalf("non-editor viewer previews did not enforce testdata permission: %d %s", previews.Code, previews.Body.String())
		}
	}
	finished := time.Now().UTC()
	result := judge.JobResult{JobID: jobID, SubmissionID: queuedJob.Job.SubmissionID, RevisionNo: queuedJob.Job.RevisionNo, RunID: queuedJob.Job.RunID, Attempt: queuedJob.Job.Attempt, Verdict: "accepted", Score: 100, CaseCount: 1, TotalTimeMS: 1, PeakMemoryKB: 16, FinishedAt: &finished,
		CaseResults: []judge.CaseResult{{JobID: jobID, RunID: queuedJob.Job.RunID, CaseID: queuedJob.Job.Tests[0].CaseID, CaseNo: 1, Verdict: "accepted", Score: 100, TimeMS: 1, PeakMemoryKB: 16}},
	}
	if err := s.handleJudgeResult(context.Background(), result); err != nil {
		t.Fatal(err)
	}
	if err := s.handleJudgeResult(context.Background(), result); err != nil {
		t.Fatalf("terminal result replay was not idempotent: %v", err)
	}
	if err := s.handleJudgeProgress(context.Background(), []judge.ProgressUpdate{{Version: "2-0", Event: started}}); err != nil {
		t.Fatalf("late progress after terminal result was not safely ignored: %v", err)
	}
	detail = doJSON(t, s, http.MethodGet, logPath, viewerToken, "")
	var progressed struct {
		Data judge.ContestBatchView `json:"data"`
	}
	resultSubmissionID, parseErr := uuid.Parse(queuedJob.Job.SubmissionID)
	if detail.Code != http.StatusOK || json.Unmarshal(detail.Body.Bytes(), &progressed) != nil || progressed.Data.RemainingSolutions != 1 || progressed.Data.RemainingContestants < 1 || progressed.Data.RemainingContestants > 2 || len(progressed.Data.Logs) != 20 || progressed.Data.Logs[1].Kind != "skipped" || progressed.Data.Logs[0].Contestant == "" || progressed.Data.Logs[0].Verdict != "accepted" || progressed.Data.Logs[0].SubmissionID == nil || *progressed.Data.Logs[0].SubmissionID != resultSubmissionID || progressed.Data.Logs[0].Cursor <= snapshot || progressed.Data.LogPage.Total != 207 || len(progressed.Data.ActivePrograms) != 0 || parseErr != nil {
		t.Fatalf("batch log/progress did not advance: %d %s", detail.Code, detail.Body.String())
	}
	frozen := readLogs(fmt.Sprintf("%s&page=2&snapshot=%d", logPath, snapshot))
	if frozen.LogPage.Total != 206 || len(frozen.Logs) != 20 || frozen.Logs[0].Cursor != secondPageCursor {
		t.Fatal("new result moved a previously visible history page")
	}
	adminLog := doJSON(t, s, http.MethodGet, fmt.Sprintf("/admin/submissions/batches/%s/log", batch.ID), adminToken, "")
	var adminLogPage struct {
		Data struct {
			Logs []judge.ContestBatchLog `json:"logs"`
		} `json:"data"`
	}
	if adminLog.Code != http.StatusOK || json.Unmarshal(adminLog.Body.Bytes(), &adminLogPage) != nil || len(adminLogPage.Data.Logs) != 20 || adminLogPage.Data.Logs[0].Verdict != "accepted" || adminLogPage.Data.Logs[0].SubmissionID == nil || *adminLogPage.Data.Logs[0].SubmissionID != resultSubmissionID {
		t.Fatalf("administrator batch log does not identify its canonical submission: %d %s", adminLog.Code, adminLog.Body.String())
	}
	rows, err := s.stateStore.DB.Query(`SELECT id,data FROM judge.outbox WHERE data->>'batchId'=$1 AND deleted_at IS NULL ORDER BY id`, batch.ID.String())
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var pendingID string
		var pendingRaw []byte
		if err := rows.Scan(&pendingID, &pendingRaw); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		if pendingID == jobID {
			continue
		}
		var pending struct {
			Job struct {
				JobID        string `json:"job_id"`
				SubmissionID string `json:"submission_id"`
				RevisionNo   int    `json:"revision_no"`
				RunID        string `json:"run_id"`
				Attempt      int    `json:"attempt"`
				Tests        []struct {
					CaseID string `json:"case_id"`
				} `json:"tests"`
			} `json:"job"`
		}
		if err := json.Unmarshal(pendingRaw, &pending); err != nil || len(pending.Job.Tests) != 1 {
			rows.Close()
			t.Fatalf("invalid pending job payload %s: %v", pendingRaw, err)
		}
		result := judge.JobResult{JobID: pending.Job.JobID, SubmissionID: pending.Job.SubmissionID, RevisionNo: pending.Job.RevisionNo, RunID: pending.Job.RunID, Attempt: pending.Job.Attempt, Verdict: "accepted", Score: 100, CaseCount: 1, TotalTimeMS: 1, PeakMemoryKB: 16,
			CaseResults: []judge.CaseResult{{JobID: pending.Job.JobID, RunID: pending.Job.RunID, CaseID: pending.Job.Tests[0].CaseID, CaseNo: 1, Verdict: "accepted", Score: 100, TimeMS: 1, PeakMemoryKB: 16}},
		}
		if err := s.handleJudgeResult(context.Background(), result); err != nil {
			rows.Close()
			t.Fatal(err)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()
	final := doJSON(t, s, http.MethodGet, fmt.Sprintf("%s/batches/%s", base, batch.ID), viewerToken, "")
	if final.Code != http.StatusOK || !strings.Contains(final.Body.String(), `"remainingSolutions":0`) || !strings.Contains(final.Body.String(), `"status":"done"`) {
		t.Fatalf("completed batch summary did not settle: %d %s", final.Code, final.Body.String())
	}
	adminFinalLogs := doJSON(t, s, http.MethodGet, fmt.Sprintf("/admin/submissions/batches/%s/log", batch.ID), adminToken, "")
	var adminFinalPage struct {
		Data struct {
			Logs []judge.ContestBatchLog `json:"logs"`
		} `json:"data"`
	}
	if adminFinalLogs.Code != http.StatusOK || json.Unmarshal(adminFinalLogs.Body.Bytes(), &adminFinalPage) != nil {
		t.Fatalf("administrator could not read completed result logs: %d %s", adminFinalLogs.Code, adminFinalLogs.Body.String())
	}
	canonicalByContestantLabel := make(map[string]uuid.UUID, 2)
	canonicalRows, err := s.stateStore.DB.Query(`SELECT contestant,label,submission_id::uuid FROM judge.contest_batch_entries WHERE batch_id=$1 AND status IN ('done','failed')`, batch.ID.String())
	if err != nil {
		t.Fatal(err)
	}
	for canonicalRows.Next() {
		var contestant, label string
		var id uuid.UUID
		if err := canonicalRows.Scan(&contestant, &label, &id); err != nil {
			canonicalRows.Close()
			t.Fatal(err)
		}
		canonicalByContestantLabel[contestant+"\x00"+label] = id
	}
	if err := canonicalRows.Err(); err != nil {
		canonicalRows.Close()
		t.Fatal(err)
	}
	canonicalRows.Close()
	if len(adminFinalPage.Data.Logs) != 20 {
		t.Fatalf("unexpected admin log page size %d", len(adminFinalPage.Data.Logs))
	}
	for _, log := range adminFinalPage.Data.Logs {
		if log.Kind == "skipped" {
			if log.SubmissionID != nil {
				t.Fatal("skip log linked to a submission")
			}
			continue
		}
		key := log.Contestant + "\x00" + log.Label
		want, ok := canonicalByContestantLabel[key]
		if log.Kind != "result" || !ok || log.SubmissionID == nil || *log.SubmissionID != want {
			t.Fatalf("unexpected result log: %+v", log)
		}
		delete(canonicalByContestantLabel, key)
	}
	if len(canonicalByContestantLabel) != 0 {
		t.Fatal("completed submissions missing from admin log")
	}
	afterBoard := doJSON(t, s, http.MethodGet, base+"/scoreboard", viewerToken, "")
	var beforeScore, afterScore struct {
		Data struct {
			ContestID string            `json:"contestId"`
			Entries   []json.RawMessage `json:"entries"`
		} `json:"data"`
	}
	if beforeBoard.Code != http.StatusOK || afterBoard.Code != http.StatusOK ||
		json.Unmarshal(beforeBoard.Body.Bytes(), &beforeScore) != nil || json.Unmarshal(afterBoard.Body.Bytes(), &afterScore) != nil ||
		beforeScore.Data.ContestID != contest.ID.String() || afterScore.Data.ContestID != contest.ID.String() ||
		len(beforeScore.Data.Entries) != 0 || len(afterScore.Data.Entries) != 0 {
		t.Fatalf("batch test changed the contest scoreboard: before=%s after=%s", beforeBoard.Body.String(), afterBoard.Body.String())
	}
	if err := s.stateStore.DB.QueryRow(`SELECT count(*) FROM judge.submissions WHERE data->'submission'->>'contestId'=$1`, contest.ID.String()).Scan(&submissions); err != nil || submissions != 0 {
		t.Fatalf("batch child leaked into contest submissions (count=%d, err=%v)", submissions, err)
	}
	contestSubmissionList := doJSON(t, s, http.MethodGet, base+"/submissions", viewerToken, "")
	if contestSubmissionList.Code != http.StatusOK || strings.Contains(contestSubmissionList.Body.String(), childID.String()) {
		t.Fatalf("batch child affected ordinary contest submission list: %d %s", contestSubmissionList.Code, contestSubmissionList.Body.String())
	}

	allSkipped := postContestBatch(t, s, base+"/batches", viewerToken, contestBatchZIP(t, map[string]string{"extras/readme.txt": "no source files"}))
	var skippedBatch struct {
		Data judge.ContestBatchView `json:"data"`
	}
	if allSkipped.Code != http.StatusAccepted || json.Unmarshal(allSkipped.Body.Bytes(), &skippedBatch) != nil || skippedBatch.Data.Status != "preparing" || skippedBatch.Data.ID == uuid.Nil {
		t.Fatalf("all-skipped archive was not durably accepted for preparation: %d %s", allSkipped.Code, allSkipped.Body.String())
	}
	prepareNextContestBatch(t, s, skippedBatch.Data.ID)
	skippedDetail := doJSON(t, s, http.MethodGet, fmt.Sprintf("%s/batches/%s?view=logs", base, skippedBatch.Data.ID), viewerToken, "")
	if skippedDetail.Code != http.StatusOK || json.Unmarshal(skippedDetail.Body.Bytes(), &skippedBatch) != nil || skippedBatch.Data.Status != "done" || skippedBatch.Data.TotalSolutions != 0 || skippedBatch.Data.SkippedCount != 1 {
		t.Fatalf("all-skipped archive did not complete with a skip log: %d %s", skippedDetail.Code, skippedDetail.Body.String())
	}
	if !strings.Contains(skippedDetail.Body.String(), `"kind":"skipped"`) || !strings.Contains(skippedDetail.Body.String(), `"path":"extras/readme.txt"`) {
		t.Fatalf("all-skipped batch detail omitted its log: %d %s", skippedDetail.Code, skippedDetail.Body.String())
	}
	adminSkipped := doJSON(t, s, http.MethodGet, fmt.Sprintf("/admin/submissions/batches/%s/log?view=logs", skippedBatch.Data.ID), adminToken, "")
	var adminSkippedPage struct {
		Data struct {
			Logs []judge.ContestBatchLog `json:"logs"`
		} `json:"data"`
	}
	if adminSkipped.Code != http.StatusOK || json.Unmarshal(adminSkipped.Body.Bytes(), &adminSkippedPage) != nil || len(adminSkippedPage.Data.Logs) != 1 || adminSkippedPage.Data.Logs[0].Kind != "skipped" || adminSkippedPage.Data.Logs[0].SubmissionID != nil || strings.Contains(adminSkipped.Body.String(), `"submissionId"`) {
		t.Fatalf("administrator skip log unexpectedly has a submission identity: %d %s", adminSkipped.Code, adminSkipped.Body.String())
	}
	providerStub := &importStub{responses: map[string]stubResponse{
		"https://0x0.st/batch-unavailable.zip": {status: http.StatusServiceUnavailable},
	}}
	s.importTransport = providerStub
	linkRequest := httptest.NewRequest(http.MethodPost, base+"/batches", strings.NewReader(`{"url":"https://0x0.st/batch-unavailable.zip"}`))
	linkRequest.Header.Set("Authorization", "Bearer "+viewerToken)
	linkRequest.Header.Set("Content-Type", "application/json")
	linkResponse := httptest.NewRecorder()
	s.Router().ServeHTTP(linkResponse, linkRequest)
	var linkReceipt struct {
		Data judge.ContestBatchView `json:"data"`
	}
	if linkResponse.Code != http.StatusAccepted || json.Unmarshal(linkResponse.Body.Bytes(), &linkReceipt) != nil || linkReceipt.Data.Status != "preparing" || linkReceipt.Data.ID == uuid.Nil || len(providerStub.calls) != 0 {
		t.Fatalf("link intake did not return before contacting the provider: %d %s calls=%d", linkResponse.Code, linkResponse.Body.String(), len(providerStub.calls))
	}
	prepareNextContestBatch(t, s, linkReceipt.Data.ID)
	linkDetail := doJSON(t, s, http.MethodGet, fmt.Sprintf("%s/batches/%s", base, linkReceipt.Data.ID), viewerToken, "")
	if linkDetail.Code != http.StatusOK || json.Unmarshal(linkDetail.Body.Bytes(), &linkReceipt) != nil || linkReceipt.Data.Status != "failed" || linkReceipt.Data.Preparation == nil || linkReceipt.Data.Preparation.Error == nil || linkReceipt.Data.Preparation.Error.Code != "import_upstream_error" || len(providerStub.calls) != 1 {
		t.Fatalf("provider failure was not recorded after deferred fetch: %d %s calls=%d", linkDetail.Code, linkDetail.Body.String(), len(providerStub.calls))
	}

	if _, err := s.teamService.BatchContestGrants(ownerID, contest.ID, teamModel.ContestACLChange{
		ExpectedRevision: 5, Subjects: []teamModel.ContestGrantSubject{{Kind: "user", ID: viewerID}},
		Permissions: []string{"batch_test"}, Effect: "deny", Reason: "revoke batch testing",
	}); err != nil {
		t.Fatal(err)
	}
	for _, methodPath := range []struct{ method, path, body string }{
		{http.MethodGet, fmt.Sprintf("%s/batches/%s", base, batch.ID), ""},
		{http.MethodPatch, fmt.Sprintf("%s/batches/%s", base, batch.ID), `{"name":"After revoke"}`},
		{http.MethodPost, base + "/batches", ""},
	} {
		if methodPath.method == http.MethodPost {
			response := postContestBatch(t, s, methodPath.path, viewerToken, zipBytes)
			if response.Code != http.StatusForbidden {
				t.Fatalf("revoked viewer POST still accepted: %d %s", response.Code, response.Body.String())
			}
		} else {
			response := doJSON(t, s, methodPath.method, methodPath.path, viewerToken, methodPath.body)
			if response.Code != http.StatusForbidden {
				t.Fatalf("revoked viewer %s still accepted: %d %s", methodPath.method, response.Code, response.Body.String())
			}
		}
	}
}

func contestBatchZIP(t *testing.T, sources map[string]string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for name, source := range sources {
		file, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write([]byte(source)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func postContestBatch(t *testing.T, s *Server, path, token string, archive []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", "contest-solutions.zip")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(archive); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, path, &body)
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("Idempotency-Key", uuid.NewString())
	response := httptest.NewRecorder()
	s.Router().ServeHTTP(response, request)
	return response
}

func prepareNextContestBatch(t *testing.T, s *Server, expectedID uuid.UUID) {
	t.Helper()
	upload, err := s.judgeService.ClaimContestBatchPreparation(context.Background())
	if err != nil {
		t.Fatalf("claim contest batch preparation: %v", err)
	}
	if upload == nil || upload.ID != expectedID {
		t.Fatalf("claimed preparation = %+v, want batch %s", upload, expectedID)
	}
	s.prepareClaimedContestBatch(context.Background(), *upload)
}
