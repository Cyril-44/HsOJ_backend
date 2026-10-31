package api

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/domain"
	"hsoj/internal/judge"
	"hsoj/internal/platform/config"
)

func TestCSPSubmissionHistoryAccess(t *testing.T) { contestSubmissionHistoryAccess(t, fixServer(t)) }
func TestSQLCSPSubmissionHistoryAccess(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "fixture-a", JWTRefreshSecret: "fixture-r"})
	closeFixture(t, s)
	contestSubmissionHistoryAccess(t, s)
}
func contestSubmissionHistoryAccess(t *testing.T, s *Server) {
	t.Helper()
	account := func(label string) (uuid.UUID, string) {
		return fixUser(t, s, label+"-"+uuid.NewString()+"@example.test")
	}
	owner, ownerToken := account("owner")
	reader, readerToken := account("contestant")
	_, otherToken := account("other-contestant")
	editor, editorToken := account("editor")
	admin, adminToken := account("admin")
	if err := s.auth.SetRole(admin, "admin"); err != nil {
		t.Fatal(err)
	}
	slug := "history-" + uuid.NewString()[:8]
	tests := contestProblemFixture(t, s, owner.String(), slug, false)
	now := time.Now().UTC()
	c, err := s.domainService.CreateContest(owner, domain.ContestInput{Name: "CSP history", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Format: domain.FormatCSP, Grants: []domain.ContestGrant{{SubjectKind: "domain", SubjectID: domain.GlobalDomainID, Permission: "view", Effect: "allow"}}, Problems: []domain.ContestProblem{{Label: "A", ProblemSlug: slug, Points: 100}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.domainService.BatchContestGrants(owner, c.ID, domain.ContestACLChange{ExpectedRevision: 1, Subjects: []domain.ContestGrantSubject{{Kind: "user", ID: editor}}, Permissions: []string{"edit"}, Effect: "allow", Reason: "collaborating editor"}); err != nil {
		t.Fatal(err)
	}
	base := "/contests/" + c.ID.String()
	submit := func(token, source string) judge.SubmissionView {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"problemLabel": "A", "language": "python/3", "source": source})
		r := doJSON(t, s, "POST", base+"/submit", token, string(body))
		if r.Code != 202 {
			t.Fatalf("submit: %d", r.Code)
		}
		var v struct{ Data judge.SubmissionView }
		if err := json.Unmarshal(r.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v.Data
	}
	first := submit(readerToken, "print(2)")
	other := submit(otherToken, "print(3)")
	event := judge.JobProgress{JobID: first.CurrentRevision.JobID.String(), RunID: first.CurrentRevision.RunID, Attempt: 1, Phase: judge.ProgressCompiled}
	if err = s.judgeService.ApplyProgress("800-1", event); err != nil {
		t.Fatalf("compilation checkpoint: %v", err)
	}
	if err = s.judgeService.ApplyResult(judge.JobResult{JobID: event.JobID, RunID: event.RunID, Attempt: 1, Verdict: "wrong_answer", CaseCount: 1, Score: 20, TotalTimeMS: 987, CaseResults: []judge.CaseResult{{JobID: event.JobID, RunID: event.RunID, CaseID: tests.Groups[0].Cases[0].ID.String(), CaseNo: 1, Verdict: "wrong_answer", Score: 20, TimeMS: 987, Output: "PRIVATE-OUTPUT"}}}); err != nil {
		t.Fatalf("initial judgment: %v", err)
	}
	// Preserve a past evaluation and create a compilation failure in the next.
	next, err := s.judgeService.Rejudge(context.Background(), owner, first.ID, "rejudge fixture", nil)
	if err != nil {
		t.Fatalf("prepare past revision: %v", err)
	}
	if err = s.judgeService.ApplyResult(judge.JobResult{JobID: next.CurrentRevision.JobID.String(), RunID: next.CurrentRevision.RunID, Attempt: next.CurrentRevision.RevisionNo, Verdict: "compile_error", CaseCount: 1, CompileError: "fixture compiler error", CaseResults: []judge.CaseResult{{JobID: next.CurrentRevision.JobID.String(), RunID: next.CurrentRevision.RunID, CaseID: tests.Groups[0].Cases[0].ID.String(), CaseNo: 1, Verdict: "compile_error"}}}); err != nil {
		t.Fatalf("failed rejudge: %v", err)
	}
	list := func(token string, want int) []judge.SubmissionView {
		t.Helper()
		r := doJSON(t, s, http.MethodGet, base+"/submissions?page=1&pageSize=100", token, "")
		if r.Code != 200 {
			t.Fatalf("list status %d", r.Code)
		}
		var v struct {
			Data struct {
				Items []judge.SubmissionView
				Total int
			}
		}
		if err := json.Unmarshal(r.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		if v.Data.Total != want || len(v.Data.Items) != want {
			t.Fatalf("visible records: total %d rows %d expected %d", v.Data.Total, len(v.Data.Items), want)
		}
		return v.Data.Items
	}
	personal := list(readerToken, 1)
	if personal[0].ID != first.ID || personal[0].CurrentRevision.CompilationStatus != "failed" || personal[0].ResultVisibility != "compile_only" {
		t.Fatalf("sealed list compilation projection: %s %s", personal[0].ResultVisibility, personal[0].CurrentRevision.CompilationStatus)
	}
	for _, token := range []string{ownerToken, editorToken, adminToken} {
		records := list(token, 2)
		for _, record := range records {
			if record.ResultVisibility != "full" {
				t.Fatal("editor has sealed records")
			}
		}
		r := doJSON(t, s, "GET", "/submissions/"+first.ID.String(), token, "")
		if r.Code != 200 {
			t.Fatalf("editor detail %d", r.Code)
		}
		var v struct{ Data judge.SubmissionView }
		json.Unmarshal(r.Body.Bytes(), &v)
		if !v.Data.SourceAvailable || v.Data.Source == nil || *v.Data.Source != "print(2)" || len(v.Data.Revisions) != 2 {
			t.Fatal("editor lost source or old evaluation")
		}
		if v.Data.CaseFilesAvailable || len(v.Data.Revisions[0].CaseResults) != 1 || v.Data.Revisions[0].CaseResults[0].Artifacts != nil {
			t.Fatal("contest file restrictions or editor testcase access changed")
		}
	}
	for _, path := range []string{"/submissions/" + first.ID.String(), "/submissions/" + first.ID.String() + "/result", "/submissions/" + first.ID.String() + "/revisions"} {
		r := doJSON(t, s, "GET", path, readerToken, "")
		if r.Code != 200 {
			t.Fatalf("own history %d", r.Code)
		}
		for _, hidden := range []string{`"score":`, `"cases":`, `"verdictCode":`, `"totalTimeMs":`, `"progress":`, "PRIVATE-OUTPUT"} {
			if strings.Contains(r.Body.String(), hidden) {
				t.Fatalf("sealed history exposed %s", hidden)
			}
		}
	}
	r := doJSON(t, s, "GET", "/submissions/"+first.ID.String(), readerToken, "")
	var own struct{ Data judge.SubmissionView }
	json.Unmarshal(r.Body.Bytes(), &own)
	if !own.Data.SourceAvailable || own.Data.Source == nil || len(own.Data.Revisions) != 2 || own.Data.UserID != reader {
		t.Fatal("entrant cannot open their old records and source")
	}
	if r := doJSON(t, s, "GET", "/submissions/"+other.ID.String(), readerToken, ""); r.Code != 403 {
		t.Fatalf("another entrant's private source visible: %d", r.Code)
	}
	// Revoking edit permission immediately removes access to others' records.
	acl, err := s.domainService.ContestACL(owner, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	var grant uuid.UUID
	for _, g := range acl.Items {
		if g.SubjectKind == "user" && g.SubjectID == editor {
			grant = g.ID
		}
	}
	if _, err = s.domainService.BatchContestGrants(owner, c.ID, domain.ContestACLChange{ExpectedRevision: acl.Revision, RevokeIDs: []uuid.UUID{grant}, Reason: "end collaboration"}); err != nil {
		t.Fatal(err)
	}
	list(editorToken, 0)
	if r := doJSON(t, s, "GET", "/submissions/"+first.ID.String(), editorToken, ""); r.Code != 403 {
		t.Fatalf("revoked editor can still read records: %d", r.Code)
	}
}
