package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	contract "hsoj/api"
	"hsoj/internal/judge"
	"hsoj/internal/problem"
)

func TestSubmissionSharingIsIndependentReversibleAndACLBound(t *testing.T) {
	f := newSubFilterFixture(t)
	items, _, err := f.s.judgeService.ListPaged(f.authorID, judge.SubmissionQuery{Scope: "mine", ProblemSlug: "sf-root-a"})
	if err != nil {
		t.Fatal(err)
	}
	var source judge.SubmissionView
	for _, item := range items {
		if item.ContestID == uuid.Nil && item.TeamID == uuid.Nil {
			source = item
		}
	}
	if source.ID == uuid.Nil {
		t.Fatal("fixture has no ordinary submission")
	}
	path := "/submissions/" + source.ID.String()
	change := func(version int, public, open bool) judge.SubmissionSharing {
		t.Helper()
		response := doJSON(t, f.s, "PATCH", path+"/sharing", f.authorToken, fmt.Sprintf(`{"expectedVersion":%d,"isPublic":%t,"isOpenSource":%t}`, version, public, open))
		if response.Code != 200 {
			t.Fatalf("sharing: %d %s", response.Code, response.Body.String())
		}
		var envelope struct{ Data judge.SubmissionSharing }
		if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		return envelope.Data
	}
	closed := change(source.Sharing.Version, true, false)
	response := doJSON(t, f.s, "GET", path, f.viewerToken, "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"sourceAvailable":false`) || strings.Contains(response.Body.String(), `"source":`) {
		t.Fatal("public results exposed private source", response.Code, response.Body.String())
	}
	if response = doJSON(t, f.s, "GET", "/submissions?scope=public&problemSlug=sf-root-a&page=1&pageSize=1", f.viewerToken, ""); response.Code != 200 || !strings.Contains(response.Body.String(), `"total":2`) {
		t.Fatal("closed-source public record missing from pagination")
	}
	for _, method := range []string{"GET", "PATCH"} {
		if response = doJSON(t, f.s, method, path+"/sharing", f.viewerToken, `{"expectedVersion":2,"isPublic":true,"isOpenSource":true}`); response.Code != 403 {
			t.Fatal("non-author changed/read sharing history", response.Code)
		}
	}
	if response = doJSON(t, f.s, "PATCH", path+"/sharing", f.authorToken, `{"expectedVersion":1,"isPublic":true,"isOpenSource":true}`); response.Code != 409 {
		t.Fatal("stale sharing accepted", response.Code)
	}
	opened := change(closed.Version, true, true)
	response = doJSON(t, f.s, "GET", path, f.viewerToken, "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"source":"print(1)"`) {
		t.Fatal("explicit source sharing failed")
	}
	if _, err := grantProblem(f.s.problemService, f.authorID, source.ProblemSlug, problem.GrantInput{Subject: problem.SubjectUser, SubjectID: f.viewerID, Permission: problem.PermissionView, Effect: problem.EffectDeny, Reason: "deny fixture viewer"}); err != nil {
		t.Fatal(err)
	}
	if response = doJSON(t, f.s, "GET", path, f.viewerToken, ""); response.Code != 403 {
		t.Fatal("sharing bypassed View denial")
	}
	private := change(opened.Version, false, false)
	if response = doJSON(t, f.s, "PATCH", path+"/sharing", f.authorToken, fmt.Sprintf(`{"expectedVersion":%d,"isPublic":false,"isOpenSource":true}`, private.Version)); response.Code != 400 {
		t.Fatal("private open-source combination accepted")
	}
	response = doJSON(t, f.s, "PATCH", path+"/sharing", f.authorToken, fmt.Sprintf(`{"expectedVersion":%d,"restoreId":%q}`, private.Version, closed.ID))
	if response.Code != 200 {
		t.Fatal("restore failed", response.Body.String())
	}
	var restored struct{ Data judge.SubmissionSharing }
	json.Unmarshal(response.Body.Bytes(), &restored)
	if restored.Data.ID == closed.ID || restored.Data.Version != private.Version+1 || restored.Data.RestoredFrom != closed.ID || !restored.Data.IsPublic || restored.Data.IsOpenSource {
		t.Fatal("restore rewrote history instead of appending")
	}
	view, err := f.s.judgeService.View(f.authorID, source.ID)
	if err != nil || view.CurrentRevisionID != source.CurrentRevisionID {
		t.Fatal("visibility update changed judging")
	}
	if _, err = f.s.judgeService.Rejudge(t.Context(), f.authorID, source.ID, "sharing survives rejudge", nil); err != nil {
		t.Fatal(err)
	}
	view, _ = f.s.judgeService.View(f.authorID, source.ID)
	if view.Sharing.ID != restored.Data.ID {
		t.Fatal("rejudge replaced sharing")
	}
	if op, ok := contract.Match(http.MethodPatch, "/submissions/{submissionId}/sharing"); !ok || op.Captcha == nil || op.Captcha.Action != "submission" {
		t.Fatal("missing verification policy")
	}
}

func TestTemporaryAndContestSharingRemainsPrivate(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "sharing-temporary@example.com")
	files := temporaryUpload(t, s, token, map[string]string{"one.in": "1", "one.out": "2"}, "")
	created, err := s.judgeService.Create(t.Context(), judge.SubmissionInput{Actor: owner, Language: "cpp/17", Temporary: &judge.TemporaryInput{TypeCode: "traditional", Source: "int main(){}", Files: files}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	path := "/submissions/" + created.ID.String() + "/sharing"
	if created.CanEditSharing {
		t.Fatal("temporary visibility editable")
	}
	for _, method := range []string{"GET", "PATCH"} {
		if response := doJSON(t, s, method, path, token, `{"expectedVersion":1,"isPublic":true,"isOpenSource":true}`); response.Code != 403 {
			t.Fatal("temporary sharing allowed", response.Code)
		}
	}
	// Contest creation itself rejects public flags, independently of handler checks.
	if _, err = s.judgeService.Create(t.Context(), judge.SubmissionInput{Actor: owner, ContestID: uuid.New(), ProblemSlug: "fixture", Public: boolPtr(true)}, nil); err != judge.ErrInvalidSubmission {
		t.Fatal("contest accepted public flag", err)
	}
}
