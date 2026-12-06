package api

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/judge"
	"hsoj/internal/platform/config"
	"hsoj/internal/problem"
	teamModel "hsoj/internal/team"
)

func TestSQLContestBatchUploadProgressAndIsolatedResults(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "contest-batch-fixture-a", JWTRefreshSecret: "contest-batch-fixture-r"})
	closeFixture(t, s)

	ownerID, _ := fixUser(t, s, uuid.NewString()+"@example.test")
	viewerID, viewerToken := fixUser(t, s, uuid.NewString()+"@example.test")
	_, outsiderToken := fixUser(t, s, uuid.NewString()+"@example.test")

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
		Permissions: []string{"view"}, Effect: "allow", Reason: "grant batch viewer access",
	}); err != nil {
		t.Fatal(err)
	}

	base := "/contests/" + contest.ID.String()
	if forbidden := doJSON(t, s, http.MethodGet, base+"/batches", outsiderToken, ""); forbidden.Code != http.StatusForbidden && forbidden.Code != http.StatusNotFound {
		t.Fatalf("unrelated account can list batches: %d %s", forbidden.Code, forbidden.Body.String())
	}
	var contestView struct {
		Data struct {
			Permissions teamModel.ContestAccess `json:"permissions"`
		} `json:"data"`
	}
	response := doJSON(t, s, http.MethodGet, base, viewerToken, "")
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &contestView) != nil || !contestView.Data.Permissions.BatchTest {
		t.Fatalf("Fully Open viewer lacks the default batch test permission: %d %s", response.Code, response.Body.String())
	}

	beforeBoard := doJSON(t, s, http.MethodGet, base+"/scoreboard", viewerToken, "")
	if beforeBoard.Code != http.StatusOK {
		t.Fatalf("scoreboard before batch: %d %s", beforeBoard.Code, beforeBoard.Body.String())
	}
	largeSources := make(map[string]string, 3)
	random := rand.New(rand.NewSource(41827))
	for _, name := range []string{"round/Alice/A.cpp"} {
		content := make([]byte, 1<<20)
		if _, err := random.Read(content); err != nil {
			t.Fatal(err)
		}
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
	if batch.ID == uuid.Nil || batch.ContestID != contest.ID || batch.TotalContestants != 2 || batch.RemainingContestants != 2 || batch.TotalSolutions != 2 || batch.RemainingSolutions != 2 || batch.TotalProblems != 2 || batch.RemainingProblems != 2 || batch.SkippedCount != 206 {
		t.Fatalf("unexpected initial batch progress: %+v", batch)
	}

	list := doJSON(t, s, http.MethodGet, base+"/batches", viewerToken, "")
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), batch.ID.String()) {
		t.Fatalf("created batch missing from collection: %d %s", list.Code, list.Body.String())
	}
	cursor := int64(0)
	skippedLogs := 0
	for pageNo := 0; pageNo < 3; pageNo++ {
		detail := doJSON(t, s, http.MethodGet, fmt.Sprintf("%s/batches/%s?after=%d", base, batch.ID, cursor), viewerToken, "")
		var page struct {
			Data judge.ContestBatchView `json:"data"`
		}
		if detail.Code != http.StatusOK || json.Unmarshal(detail.Body.Bytes(), &page) != nil {
			t.Fatalf("initial skip log page %d: %d %s", pageNo, detail.Code, detail.Body.String())
		}
		if len(page.Data.Logs) == 0 || (pageNo < 2 && !page.Data.HasMore) {
			t.Fatalf("skip log page %d is incomplete: %+v", pageNo, page.Data)
		}
		for _, log := range page.Data.Logs {
			if log.Kind != "skipped" || log.Cursor <= cursor || log.Path == "" || log.Reason == "" {
				t.Fatalf("unexpected skip log ordering/content: %+v after=%d", log, cursor)
			}
			cursor = log.Cursor
			skippedLogs++
		}
	}
	if skippedLogs != 206 {
		t.Fatalf("got %d skip logs; want 206", skippedLogs)
	}
	detail := doJSON(t, s, http.MethodGet, fmt.Sprintf("%s/batches/%s?after=%d", base, batch.ID, cursor), viewerToken, "")
	if detail.Code != http.StatusOK || !strings.Contains(detail.Body.String(), `"remainingSolutions":2`) {
		t.Fatalf("initial progress detail: %d %s", detail.Code, detail.Body.String())
	}

	var submissions int
	if err := s.stateStore.DB.QueryRow(`SELECT count(*) FROM judge.submissions WHERE data->'submission'->>'contestId'=$1`, contest.ID.String()).Scan(&submissions); err != nil {
		t.Fatal(err)
	}
	if submissions != 0 {
		t.Fatalf("batch created %d ordinary submissions", submissions)
	}
	var queuedJobs int
	if err := s.stateStore.DB.QueryRow(`SELECT count(*) FROM judge.outbox WHERE data->>'batchId'=$1 AND data->>'batchEntryId' IS NOT NULL AND deleted_at IS NULL`, batch.ID.String()).Scan(&queuedJobs); err != nil {
		t.Fatal(err)
	}
	if queuedJobs != 2 {
		t.Fatalf("expected two durable judge jobs after skipping the oversized source, got %d", queuedJobs)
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
			Job struct {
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

	// Deliver a worker-shaped accepted result through the same durable sample
	// result path used by the result consumer.
	var jobID string
	var raw []byte
	if err := s.stateStore.DB.QueryRow(`SELECT id,data FROM judge.outbox WHERE data->>'batchId'=$1 AND deleted_at IS NULL ORDER BY id LIMIT 1`, batch.ID.String()).Scan(&jobID, &raw); err != nil {
		t.Fatal(err)
	}
	var queuedJob struct {
		Job struct {
			JobID   string `json:"job_id"`
			RunID   string `json:"run_id"`
			Attempt int    `json:"attempt"`
			Tests   []struct {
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
	finished := time.Now().UTC()
	result := judge.JobResult{JobID: jobID, RunID: queuedJob.Job.RunID, Attempt: queuedJob.Job.Attempt, Verdict: "accepted", Score: 100, CaseCount: 1, TotalTimeMS: 1, PeakMemoryKB: 16, FinishedAt: &finished,
		CaseResults: []judge.CaseResult{{JobID: jobID, RunID: queuedJob.Job.RunID, CaseID: queuedJob.Job.Tests[0].CaseID, CaseNo: 1, Verdict: "accepted", Score: 100, TimeMS: 1, PeakMemoryKB: 16}},
	}
	if err := s.judgeService.StoreSampleResult(result); err != nil {
		t.Fatal(err)
	}
	detail = doJSON(t, s, http.MethodGet, fmt.Sprintf("%s/batches/%s?after=%d", base, batch.ID, cursor), viewerToken, "")
	var progressed struct {
		Data judge.ContestBatchView `json:"data"`
	}
	if detail.Code != http.StatusOK || json.Unmarshal(detail.Body.Bytes(), &progressed) != nil || progressed.Data.RemainingSolutions != 1 || progressed.Data.RemainingContestants < 1 || progressed.Data.RemainingContestants > 2 || len(progressed.Data.Logs) != 1 || progressed.Data.Logs[0].Contestant == "" || progressed.Data.Logs[0].Verdict != "accepted" || progressed.Data.NextCursor <= 0 {
		t.Fatalf("batch log/progress did not advance: %d %s", detail.Code, detail.Body.String())
	}
	cursor = progressed.Data.NextCursor
	page := doJSON(t, s, http.MethodGet, fmt.Sprintf("%s/batches/%s?after=%d", base, batch.ID, cursor), viewerToken, "")
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `"logs":[]`) {
		t.Fatalf("after-cursor read repeated the log: %d %s", page.Code, page.Body.String())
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
				JobID   string `json:"job_id"`
				RunID   string `json:"run_id"`
				Attempt int    `json:"attempt"`
				Tests   []struct {
					CaseID string `json:"case_id"`
				} `json:"tests"`
			} `json:"job"`
		}
		if err := json.Unmarshal(pendingRaw, &pending); err != nil || len(pending.Job.Tests) != 1 {
			rows.Close()
			t.Fatalf("invalid pending job payload %s: %v", pendingRaw, err)
		}
		result := judge.JobResult{JobID: pending.Job.JobID, RunID: pending.Job.RunID, Attempt: pending.Job.Attempt, Verdict: "accepted", Score: 100, CaseCount: 1, TotalTimeMS: 1, PeakMemoryKB: 16,
			CaseResults: []judge.CaseResult{{JobID: pending.Job.JobID, RunID: pending.Job.RunID, CaseID: pending.Job.Tests[0].CaseID, CaseNo: 1, Verdict: "accepted", Score: 100, TimeMS: 1, PeakMemoryKB: 16}},
		}
		if err := s.judgeService.StoreSampleResult(result); err != nil {
			rows.Close()
			t.Fatal(err)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()
	final := doJSON(t, s, http.MethodGet, fmt.Sprintf("%s/batches/%s?after=0", base, batch.ID), viewerToken, "")
	if final.Code != http.StatusOK || !strings.Contains(final.Body.String(), `"remainingSolutions":0`) || !strings.Contains(final.Body.String(), `"status":"done"`) {
		t.Fatalf("completed batch summary did not settle: %d %s", final.Code, final.Body.String())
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
		t.Fatalf("batch result created a normal submission (count=%d, err=%v)", submissions, err)
	}

	allSkipped := postContestBatch(t, s, base+"/batches", viewerToken, contestBatchZIP(t, map[string]string{"extras/readme.txt": "no source files"}))
	var skippedBatch struct {
		Data judge.ContestBatchView `json:"data"`
	}
	if allSkipped.Code != http.StatusAccepted || json.Unmarshal(allSkipped.Body.Bytes(), &skippedBatch) != nil || skippedBatch.Data.Status != "done" || skippedBatch.Data.TotalSolutions != 0 || skippedBatch.Data.SkippedCount != 1 {
		t.Fatalf("all-skipped archive did not complete with a skip log: %d %s", allSkipped.Code, allSkipped.Body.String())
	}
	skippedDetail := doJSON(t, s, http.MethodGet, fmt.Sprintf("%s/batches/%s?after=0", base, skippedBatch.Data.ID), viewerToken, "")
	if skippedDetail.Code != http.StatusOK || !strings.Contains(skippedDetail.Body.String(), `"kind":"skipped"`) || !strings.Contains(skippedDetail.Body.String(), `"path":"extras/readme.txt"`) {
		t.Fatalf("all-skipped batch detail omitted its log: %d %s", skippedDetail.Code, skippedDetail.Body.String())
	}

	if _, err := s.teamService.BatchContestGrants(ownerID, contest.ID, teamModel.ContestACLChange{
		ExpectedRevision: 2, Subjects: []teamModel.ContestGrantSubject{{Kind: "user", ID: viewerID}},
		Permissions: []string{"batch_test"}, Effect: "deny", Reason: "revoke batch testing",
	}); err != nil {
		t.Fatal(err)
	}
	for _, methodPath := range []struct{ method, path string }{
		{http.MethodGet, fmt.Sprintf("%s/batches/%s?after=0", base, batch.ID)},
		{http.MethodPost, base + "/batches"},
	} {
		if methodPath.method == http.MethodPost {
			response := postContestBatch(t, s, methodPath.path, viewerToken, zipBytes)
			if response.Code != http.StatusForbidden {
				t.Fatalf("revoked viewer POST still accepted: %d %s", response.Code, response.Body.String())
			}
		} else {
			response := doJSON(t, s, methodPath.method, methodPath.path, viewerToken, "")
			if response.Code != http.StatusForbidden {
				t.Fatalf("revoked viewer GET still accepted: %d %s", response.Code, response.Body.String())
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
