package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
	"hsoj/internal/problem"
)

func TestSQLSubmissionInlineTestdataDownloadUsesPinnedRevisionAndPolicy(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "submission-testdata-a", JWTRefreshSecret: "submission-testdata-r"})
	closeFixture(t, s)
	sinkBootstrapAdmin(t, s)
	owner, ownerToken := fixUser(t, s, uuid.NewString()+"@example.test")
	viewer, viewerToken := fixUser(t, s, uuid.NewString()+"@example.test")
	_, outsiderToken := fixUser(t, s, uuid.NewString()+"@example.test")
	slug := "submission-inline-" + uuid.NewString()[:8]
	p, err := s.problemService.CreateProblem(owner, problem.ProblemInput{
		Slug: slug, TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144,
		Branches: []problem.LocalizedContent{{Branch: "Default", Language: "en-US", Title: "Inline testcase"}},
		Grants:   []problem.GrantInput{{Subject: problem.SubjectUser, SubjectID: viewer, Permission: problem.PermissionView, Effect: problem.EffectAllow}},
	})
	if err != nil {
		t.Fatal(err)
	}
	acl, err := s.problemService.ACL(owner, slug)
	if err != nil {
		t.Fatal(err)
	}
	if acl.TestdataDownloadsEnabled {
		t.Fatal("testdata downloads must start disabled")
	}

	content := strings.Repeat("full-inline-testdata-题\n", 350)
	caseID, submissionID, revisionID := "sql-case-"+uuid.NewString(), uuid.New(), uuid.New()
	now := time.Now().UTC()
	submissionData, err := json.Marshal(map[string]any{"submission": map[string]any{
		"id": submissionID, "userId": owner, "problemId": p.ID, "problemSlug": slug,
		"problemTitle": "Inline testcase", "language": "python/3", "currentRevisionId": revisionID,
		"createdAt": now, "updatedAt": now,
		"sharing": map[string]any{"id": uuid.New(), "version": 1, "isPublic": true, "isOpenSource": false, "changedBy": owner, "createdAt": now},
	}})
	if err != nil {
		t.Fatal(err)
	}
	caseRecord := map[string]any{"caseId": caseID, "caseNo": 1, "status": "finished", "verdict": "accepted", "score": 100,
		"artifacts": map[string]any{
			"input":  map[string]any{"bytes": len(content), "truncated": true},
			"output": map[string]any{"preview": "sql-protected-output", "bytes": len("sql-protected-output"), "truncated": false},
		}}
	revisionData, err := json.Marshal(map[string]any{
		"revision":  map[string]any{"id": revisionID, "revisionNo": 1, "cases": []any{caseRecord}},
		"scoreMeta": map[string]any{"Cases": map[string]any{caseID: map[string]any{"InputBytes": len(content), "InputText": content}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.stateStore.DB.Exec(`INSERT INTO judge.submissions(parent_id,id,data,updated_at) VALUES('', $1, $2, $3)`, submissionID.String(), submissionData, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.stateStore.DB.Exec(`INSERT INTO judge.revisions(parent_id,id,data,updated_at) VALUES($1, $2, $3, $4)`, submissionID.String(), revisionID.String(), revisionData, now); err != nil {
		t.Fatal(err)
	}

	base := fmt.Sprintf("/submissions/%s/revisions/%s/cases/%s", submissionID, revisionID, caseID)
	preview := func(token, kind string) (int, caseFilePreview) {
		t.Helper()
		record := doJSON(t, s, http.MethodGet, base+"/previews", token, "")
		if record.Code != http.StatusOK {
			t.Fatalf("preview status=%d body=%s", record.Code, record.Body.String())
		}
		var response struct {
			Data struct {
				Artifacts map[string]caseFilePreview `json:"artifacts"`
			} `json:"data"`
		}
		if err := json.Unmarshal(record.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return record.Code, response.Data.Artifacts[kind]
	}
	_, ownerPreview := preview(ownerToken, "input")
	if ownerPreview.Status != "ready" || !ownerPreview.Downloadable || ownerPreview.Preview == nil || len(*ownerPreview.Preview) > 1024 || !ownerPreview.Truncated || ownerPreview.Bytes != int64(len(content)) {
		t.Fatalf("owner inline preview metadata mismatch: %+v", ownerPreview)
	}
	s.stateStore.DB.SetMaxOpenConns(1)
	ownerResult := doJSON(t, s, http.MethodGet, fmt.Sprintf("/submissions/%s/result", submissionID), ownerToken, "")
	s.stateStore.DB.SetMaxOpenConns(8)
	if ownerResult.Code != http.StatusOK {
		t.Fatalf("owner SQL result view with one pool connection: %d %s", ownerResult.Code, ownerResult.Body.String())
	}
	if record := doJSON(t, s, http.MethodGet, base+"/testdata/input", viewerToken, ""); record.Code != http.StatusForbidden {
		t.Fatalf("viewer downloaded while policy disabled: %d %s", record.Code, record.Body.String())
	}
	_, hiddenOutput := preview(viewerToken, "output")
	if hiddenOutput.Status != "forbidden" || hiddenOutput.Preview != nil {
		t.Fatalf("SQL output preview escaped while downloads were disabled: %+v", hiddenOutput)
	}
	result := doJSON(t, s, http.MethodGet, fmt.Sprintf("/submissions/%s/result", submissionID), viewerToken, "")
	if result.Code != http.StatusOK {
		t.Fatalf("SQL result view status=%d body=%s", result.Code, result.Body.String())
	}
	var resultBody struct {
		Data struct {
			CaseResults []struct {
				Artifacts map[string]json.RawMessage `json:"artifacts"`
			} `json:"cases"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result.Body.Bytes(), &resultBody); err != nil || len(resultBody.Data.CaseResults) != 1 {
		t.Fatalf("decode SQL result projection: cases=%d err=%v", len(resultBody.Data.CaseResults), err)
	}
	if _, exists := resultBody.Data.CaseResults[0].Artifacts["output"]; exists {
		t.Fatal("SQL result exposed an output descriptor while downloads were disabled")
	}
	if record := doJSON(t, s, http.MethodGet, base+"/previews", outsiderToken, ""); record.Code != http.StatusForbidden {
		t.Fatalf("outsider read submission preview: %d", record.Code)
	}

	if _, err := s.problemService.SetTestdataDownloadsEnabled(owner, slug, acl.RevisionNo, true, "enable inline testcase download regression"); err != nil {
		t.Fatal(err)
	}
	_, viewerPreview := preview(viewerToken, "input")
	if viewerPreview.Status != "ready" || !viewerPreview.Downloadable || viewerPreview.Preview == nil || len(*viewerPreview.Preview) > 1024 {
		t.Fatalf("policy-authorized viewer preview metadata mismatch: %+v", viewerPreview)
	}
	_, visibleOutput := preview(viewerToken, "output")
	if visibleOutput.Status != "ready" || visibleOutput.Preview == nil || *visibleOutput.Preview != "sql-protected-output" {
		t.Fatalf("SQL output preview did not follow enabled policy: %+v", visibleOutput)
	}
	record := doJSON(t, s, http.MethodGet, base+"/testdata/input", viewerToken, "")
	if record.Code != http.StatusOK || record.Body.String() != content {
		t.Fatalf("full SQL inline download mismatch: status=%d bytes=%d", record.Code, record.Body.Len())
	}
	if record := doJSON(t, s, http.MethodGet, fmt.Sprintf("/submissions/%s/revisions/%s/cases/%s/testdata/input", submissionID, uuid.New(), caseID), ownerToken, ""); record.Code != http.StatusNotFound {
		t.Fatalf("mismatched pinned revision was accepted: %d", record.Code)
	}
	if record := doJSON(t, s, http.MethodGet, base+"/testdata/input", outsiderToken, ""); record.Code != http.StatusForbidden {
		t.Fatalf("non-owner without submission visibility downloaded: %d", record.Code)
	}
}
