package api

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hsoj/internal/problem"
	teamModel "hsoj/internal/team"
)

// Reader responses (detail, revisions, list) must never carry secret code
// assets or their file ids; editors keep the full — normalized — config.
func TestJudgeConfigReaderProjectionRoutes(t *testing.T) {
	s := fixServer(t)
	_, ownerToken := fixUser(t, s, "proj-owner@hsoj.local")
	_, viewerToken := fixUser(t, s, "proj-viewer@hsoj.local")

	created := doJSON(t, s, http.MethodPost, "/problems", ownerToken, `{
		"slug":"projection-task","branches":[{"branch":"zh-CN","title":"投影"}],
		"typeCode":"traditional",
		"typeConfig":{
			"checker":{"kind":"testlib","source":{"text":"SECRET-CHECKER"}},
			"headers":[{"name":"lib.h","source":{"text":"SECRET-HEADER"}}],
			"wrap":{"prepend":{"text":"SECRET-PREPEND"}}
		},
		"grants":[{"subjectKind":"sitewide","permission":"view","effect":"allow"}],"timeLimitMs":1000,"memoryLimitKb":262144
	}`)
	if created.Code != http.StatusCreated {
		t.Fatalf("create problem: %d %s", created.Code, created.Body.String())
	}
	var response struct{ Data problem.ProblemDetail }
	if err := json.Unmarshal(created.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if record := doJSON(t, s, http.MethodPost, "/problems/projection-task/publish", ownerToken,
		`{"expectedRevisions":{"statement":1,"config":1,"testdata":1},"reason":"publish fixture"}`); record.Code != http.StatusOK {
		t.Fatalf("publish: %d %s", record.Code, record.Body.String())
	}

	// Authoring normalizes inline code into problem-bound testdata files:
	// the editor's own response carries file ids, never the source text.
	ownerDetail := doJSON(t, s, http.MethodGet, "/problems/projection-task", ownerToken, "")
	if ownerDetail.Code != http.StatusOK {
		t.Fatalf("owner detail: %d %s", ownerDetail.Code, ownerDetail.Body.String())
	}
	ownerBody := ownerDetail.Body.String()
	if strings.Contains(ownerBody, "SECRET") {
		t.Fatalf("authoring must not echo inline source: %s", ownerBody)
	}
	if !strings.Contains(ownerBody, `"fileId"`) || !strings.Contains(ownerBody, `"kind":"testlib"`) {
		t.Fatalf("editor response must keep the normalized full config: %s", ownerBody)
	}

	// A public-problem viewer sees only the submission-facing projection on
	// every read surface — detail (current + history), revisions, list.
	for _, tc := range []struct {
		name   string
		path   string
		token  string
		wantOn bool // projection facts that must be present
	}{
		{"viewer detail", "/problems/projection-task", viewerToken, true},
		{"viewer list", "/problems", viewerToken, true},
	} {
		record := doJSON(t, s, http.MethodGet, tc.path, tc.token, "")
		if record.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", tc.name, record.Code, record.Body.String())
		}
		body := record.Body.String()
		for _, secret := range []string{"SECRET", `"fileId"`, `"text"`} {
			if strings.Contains(body, secret) {
				t.Fatalf("%s leaked %q: %s", tc.name, secret, body)
			}
		}
		if tc.wantOn {
			for _, fact := range []string{`"kind":"testlib"`, `"lib.h"`, `"prepend":true`} {
				if !strings.Contains(body, fact) {
					t.Fatalf("%s lost submission fact %q: %s", tc.name, fact, body)
				}
			}
		}
	}
}

// Assets-category files are downloadable by any authenticated user, so they
// must be rejected as judge-config sources; the same holds for another
// problem's testdata files.
func TestJudgeConfigRejectsDownloadableSources(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "bypass-owner@hsoj.local")
	if _, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug: "bypass-task", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Bypass"}}, TypeCode: "traditional",
		TimeLimitMS: 1000, MemoryLimitKB: 262144,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug: "other-task", Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Other"}}, TypeCode: "traditional",
		TimeLimitMS: 1000, MemoryLimitKB: 262144,
	}); err != nil {
		t.Fatal(err)
	}

	assetsUpload := doJSON(t, s, http.MethodPost, "/personal/files", ownerToken,
		`{"category":"assets","contentType":"text/x-c++src","content":"LEAKED-CHECKER"}`)
	if assetsUpload.Code != http.StatusCreated {
		t.Fatalf("assets upload: %d %s", assetsUpload.Code, assetsUpload.Body.String())
	}
	var assetsFile struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(assetsUpload.Body.Bytes(), &assetsFile); err != nil {
		t.Fatal(err)
	}
	patch := `{"typeConfig":{"checker":{"kind":"testlib","source":{"fileId":"` + assetsFile.Data.ID + `"}}}}`
	if record := patchEditorJSON(t, s, "bypass-task", ownerToken, patch); record.Code != http.StatusBadRequest {
		t.Fatalf("assets-category checker source must 400: %d %s", record.Code, record.Body.String())
	}

	otherBody := &bytes.Buffer{}
	otherForm := multipart.NewWriter(otherBody)
	otherForm.WriteField("category", "testdata")
	otherForm.WriteField("problemSlug", "other-task")
	part, _ := otherForm.CreateFormFile("file", "other-checker.cpp")
	io.WriteString(part, "OTHERS-CHECKER")
	otherForm.Close()
	otherReq := httptest.NewRequest(http.MethodPost, "/personal/files/upload", otherBody)
	otherReq.Header.Set("Content-Type", otherForm.FormDataContentType())
	otherReq.Header.Set("Authorization", "Bearer "+ownerToken)
	otherReq.Header.Set("X-Recaptcha-Token", "file_write-t")
	otherUpload := httptest.NewRecorder()

	s.Router().ServeHTTP(otherUpload, otherReq)
	if otherUpload.Code != http.StatusCreated {
		t.Fatalf("other testdata upload: %d %s", otherUpload.Code, otherUpload.Body.String())
	}
	var otherFile struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(otherUpload.Body.Bytes(), &otherFile); err != nil {
		t.Fatal(err)
	}
	patch = `{"typeConfig":{"checker":{"kind":"testlib","source":{"fileId":"` + otherFile.Data.ID + `"}}}}`
	if record := patchEditorJSON(t, s, "bypass-task", ownerToken, patch); record.Code != http.StatusBadRequest {
		t.Fatalf("foreign testdata checker source must 400: %d %s", record.Code, record.Body.String())
	}

	// Sanity: the problem's own testdata file is accepted and the stored
	// config keeps it for the judge pipeline.
	ownBody := &bytes.Buffer{}
	ownForm := multipart.NewWriter(ownBody)
	ownForm.WriteField("category", "testdata")
	ownForm.WriteField("problemSlug", "bypass-task")
	ownPart, _ := ownForm.CreateFormFile("file", "own-checker.cpp")
	io.WriteString(ownPart, "OWN-CHECKER")
	ownForm.Close()
	ownReq := httptest.NewRequest(http.MethodPost, "/personal/files/upload", ownBody)
	ownReq.Header.Set("Content-Type", ownForm.FormDataContentType())
	ownReq.Header.Set("Authorization", "Bearer "+ownerToken)
	ownReq.Header.Set("X-Recaptcha-Token", "file_write-t")
	ownUpload := httptest.NewRecorder()

	s.Router().ServeHTTP(ownUpload, ownReq)
	if ownUpload.Code != http.StatusCreated {
		t.Fatalf("own testdata upload: %d %s", ownUpload.Code, ownUpload.Body.String())
	}
	var ownFile struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(ownUpload.Body.Bytes(), &ownFile); err != nil {
		t.Fatal(err)
	}
	patch = `{"typeConfig":{"checker":{"kind":"testlib","source":{"fileId":"` + ownFile.Data.ID + `"}}}}`
	if record := patchEditorJSON(t, s, "bypass-task", ownerToken, patch); record.Code != http.StatusOK {
		t.Fatalf("own testdata checker source must be accepted: %d %s", record.Code, record.Body.String())
	}
}

// The contest problem endpoint is the only read path for a team-private
// contest problem: eligible contestants may read it inside the window,
// observers and ineligible users may not, managers and platform admins
// can prepare outside the window, and only safe submission config is returned.
func TestContestProblemSubmissionConfigRoute(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "cfg-owner@hsoj.local")
	memberID, memberToken := fixUser(t, s, "cfg-member@hsoj.local")
	outsiderID, outsiderToken := fixUser(t, s, "cfg-outsider@hsoj.local")
	_ = outsiderID

	team, err := s.teamService.CreateTeam(ownerID, teamModel.TeamInput{Name: "CfgTeam", JoinType: teamModel.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.teamService.JoinByUUID(memberID, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}

	// A dual-source communication problem, private in the team domain.
	created, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug: "cfg-contest-task", Branches: []problem.LocalizedContent{{Branch: "zh-CN", Title: "通信赛题"}},
		TypeCode: "communication",
		TypeConfig: map[string]any{
			"interactor":    map[string]any{"text": "SECRET-INTERACTOR"},
			"communication": map[string]any{"mode": "dual_source"},
		},
		TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(s.problemService, ownerID, "cfg-contest-task", created.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	runningContest, err := s.teamService.CreateContest(ownerID, teamModel.ContestInput{
		TeamID: team.ID, Name: "Cfg Cup", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
		Format: teamModel.FormatFullyOpen, Problems: []teamModel.ContestProblem{{Label: "A", ProblemSlug: "cfg-contest-task", Points: 100}},
	})
	if err != nil {
		t.Fatal(err)
	}
	futureContest, err := s.teamService.CreateContest(ownerID, teamModel.ContestInput{
		TeamID: team.ID, Name: "Cfg Future Cup", StartsAt: now.Add(time.Hour), EndsAt: now.Add(2 * time.Hour),
		Format: teamModel.FormatFullyOpen, Problems: []teamModel.ContestProblem{{Label: "A", ProblemSlug: "cfg-contest-task", Points: 100}},
	})
	if err != nil {
		t.Fatal(err)
	}

	path := "/contests/" + runningContest.ID.String() + "/problems/A"

	// The plain problem read stays invisible for the member: the contest
	// endpoint is the only access path.
	if record := doJSON(t, s, http.MethodGet, "/problems/cfg-contest-task", memberToken, ""); record.Code != http.StatusNotFound {
		t.Fatalf("private problem must stay hidden on the plain route: %d", record.Code)
	}

	// Eligible domain members may read linked statements before registering.
	if record := doJSON(t, s, http.MethodGet, path, memberToken, ""); record.Code != http.StatusOK {
		t.Fatalf("unregistered read: %d %s", record.Code, record.Body.String())
	}
	if err := s.teamService.Register(memberID, runningContest.ID); err != nil {
		t.Fatal(err)
	}

	// Registered contestant inside the window: full reader projection with
	// the communication mode and no secret code.
	record := doJSON(t, s, http.MethodGet, path, memberToken, "")
	if record.Code != http.StatusOK {
		t.Fatalf("registered read: %d %s", record.Code, record.Body.String())
	}
	body := record.Body.String()
	if !strings.Contains(body, `"mode":"dual_source"`) || !strings.Contains(body, "通信赛题") {
		t.Fatalf("contest problem payload lost facts: %s", body)
	}
	for _, secret := range []string{"SECRET", `"fileId"`, `"text"`} {
		if strings.Contains(body, secret) {
			t.Fatalf("contest problem payload leaked %q: %s", secret, body)
		}
	}

	// Outsider (non-participant, not a team member): no contest view.
	if record := doJSON(t, s, http.MethodGet, path, outsiderToken, ""); record.Code != http.StatusNotFound {
		t.Fatalf("outsider read must be hidden: %d %s", record.Code, record.Body.String())
	}

	// A direct view denial overrides team membership and prior registration.
	observerID, observerToken := fixUser(t, s, "cfg-observer@hsoj.local")
	if _, err := s.teamService.JoinByUUID(observerID, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.teamService.Register(observerID, runningContest.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.teamService.BatchContestGrants(ownerID, runningContest.ID, teamModel.ContestACLChange{ExpectedRevision: 1, Subjects: []teamModel.ContestGrantSubject{{Kind: "user", ID: observerID}}, Permissions: []string{"view"}, Effect: "deny", Reason: "revoke access"}); err != nil {
		t.Fatal(err)
	}
	if record := doJSON(t, s, http.MethodGet, path, observerToken, ""); record.Code != http.StatusNotFound {
		t.Fatalf("denied read must be rejected: %d %s", record.Code, record.Body.String())
	}

	// Outside the window: contestants are blocked, the contest manager and a
	// platform admin are not.
	futurePath := "/contests/" + futureContest.ID.String() + "/problems/A"
	if err := s.teamService.Register(memberID, futureContest.ID); err != nil {
		t.Fatal(err)
	}
	if record := doJSON(t, s, http.MethodGet, futurePath, memberToken, ""); record.Code != http.StatusForbidden || !strings.Contains(record.Body.String(), "contest_not_running") {
		t.Fatalf("out-of-window contestant read: %d %s", record.Code, record.Body.String())
	}
	if record := doJSON(t, s, http.MethodGet, futurePath, ownerToken, ""); record.Code != http.StatusOK {
		t.Fatalf("contest manager must bypass the window: %d %s", record.Code, record.Body.String())
	}
	adminID, adminToken := fixUser(t, s, "cfg-admin@hsoj.local")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	if record := doJSON(t, s, http.MethodGet, futurePath, adminToken, ""); record.Code != http.StatusOK {
		t.Fatalf("platform admin must bypass the window: %d %s", record.Code, record.Body.String())
	}

	// Contest detail keeps linked metadata secret before the start, then exposes
	// it after the end without granting scoped statement access to ordinary viewers.
	futureDetailPath := "/contests/" + futureContest.ID.String()
	if record := doJSON(t, s, http.MethodGet, futureDetailPath, memberToken, ""); record.Code != http.StatusOK || strings.Contains(record.Body.String(), `"problemSlug":"cfg-contest-task"`) {
		t.Fatalf("upcoming contest must hide linked problem metadata: %d %s", record.Code, record.Body.String())
	}
	endedStart, endedAt := now.Add(-2*time.Hour), now.Add(-time.Hour)
	if _, err := s.teamService.UpdateContest(ownerID, futureContest.ID, teamModel.ContestUpdate{StartsAt: &endedStart, EndsAt: &endedAt, Reason: "end fixture"}); err != nil {
		t.Fatal(err)
	}
	endedDetail := doJSON(t, s, http.MethodGet, futureDetailPath, memberToken, "")
	if endedDetail.Code != http.StatusOK || !strings.Contains(endedDetail.Body.String(), `"problemSlug":"cfg-contest-task"`) {
		t.Fatalf("ended contest should expose linked problem metadata: %d %s", endedDetail.Code, endedDetail.Body.String())
	}
	if record := doJSON(t, s, http.MethodGet, futurePath, memberToken, ""); record.Code != http.StatusForbidden {
		t.Fatalf("ended contest must not grant scoped statement access: %d %s", record.Code, record.Body.String())
	}

	// Unknown labels resolve to 404.
	if record := doJSON(t, s, http.MethodGet, "/contests/"+runningContest.ID.String()+"/problems/Z", memberToken, ""); record.Code != http.StatusNotFound {
		t.Fatalf("unknown label: %d", record.Code)
	}
}
