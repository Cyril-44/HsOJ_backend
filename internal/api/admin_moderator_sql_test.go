package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
	"hsoj/internal/problem"
	"hsoj/internal/recaptcha"
	"hsoj/internal/social"
	teamModel "hsoj/internal/team"
)

// This fixture exercises platform capabilities through the public HTTP surface.
// It requires a disposable PostgreSQL database, as do the other SQL API tests.
func TestSQLModeratorPlatformCapabilities(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "moderator-fixture-a", JWTRefreshSecret: "moderator-fixture-r"})
	closeFixture(t, s)

	identity := uuid.NewString()
	adminID, adminToken := fixUser(t, s, identity+"-admin@example.test")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	moderatorID, moderatorToken := fixUser(t, s, identity+"-moderator@example.test")
	if err := s.auth.SetRole(moderatorID, "moderator"); err != nil {
		t.Fatal(err)
	}
	otherModID, _ := fixUser(t, s, identity+"-other-moderator@example.test")
	if err := s.auth.SetRole(otherModID, "moderator"); err != nil {
		t.Fatal(err)
	}
	userEmail := identity + "-user@example.test"
	userID, userToken := fixUser(t, s, userEmail)
	secondAdminID, _ := fixUser(t, s, identity+"-second-admin@example.test")
	if err := s.auth.SetRole(secondAdminID, "admin"); err != nil {
		t.Fatal(err)
	}
	request := func(method, path, token string, body any, want int) *httptest.ResponseRecorder {
		t.Helper()
		b := ""
		if body != nil {
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			b = string(raw)
		}
		r := doJSON(t, s, method, path, token, b)
		if r.Code != want {
			t.Errorf("%s %s got %d want %d: %s", method, path, r.Code, want, r.Body.String())
		}
		return r
	}
	create := request(http.MethodPost, "/pastes", userToken, social.PasteInput{Body: "moderator restore fixture", IsPublic: true}, http.StatusOK)
	var created struct {
		Data social.Paste `json:"data"`
	}
	if err := json.Unmarshal(create.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	deletedPaste := created.Data
	request(http.MethodDelete, "/pastes/"+deletedPaste.ID.String(), userToken, social.PasteInput{ExpectedVersion: 1, Reason: "moderator restore fixture delete"}, http.StatusOK)
	// Site-only capabilities are rejected for an ordinary user on a team scope,
	// and a malformed site batch cannot partially add a valid capability.
	team, err := s.teamService.CreateTeam(userID, teamModel.TeamInput{Name: "Moderator authorization fixture", JoinType: teamModel.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	request(http.MethodPost, "/teams/"+team.ID.String()+"/members/permissions", userToken, map[string]any{
		"reason":  "reject site capability in team scope",
		"updates": []any{map[string]any{"userId": userID, "allow": []string{"admin.logs.view"}}},
	}, http.StatusBadRequest)
	request(http.MethodPost, "/admin/users/permissions", adminToken, map[string]any{
		"reason": "ordinary users cannot receive site capabilities",
		"updates": []any{
			map[string]any{"userId": moderatorID, "allow": []string{"admin.logs.view"}},
			map[string]any{"userId": userID, "allow": []string{"admin.logs.view"}},
		},
	}, http.StatusBadRequest)
	contestSlug := "moderator-contest-" + uuid.NewString()[:8]
	if _, err := s.problemService.CreateProblem(adminID, problem.ProblemInput{Slug: contestSlug, Branches: []problem.LocalizedContent{{Branch: "en-US", Title: "Active contest fixture"}}, TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	contest, err := s.teamService.CreateContest(adminID, teamModel.ContestInput{Name: "Moderator active contest fixture", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Format: teamModel.FormatFullyOpen, Problems: []teamModel.ContestProblem{{Label: "A", ProblemSlug: contestSlug, Points: 100}}, AuthorizedProblemIDs: contestProblemIDs(t, s, adminID, contestSlug)})
	if err != nil {
		t.Fatal(err)
	}
	submissionID, revisionID := uuid.New(), uuid.New()
	createdAt := now.Add(-time.Minute)
	submission, _ := json.Marshal(map[string]any{"submission": map[string]any{"id": submissionID, "userId": userID, "problemId": uuid.Nil, "problemSlug": contestSlug, "problemTitle": "Active contest fixture", "language": "cpp/17", "contestId": contest.ID, "currentRevisionId": revisionID, "createdAt": createdAt, "sharing": map[string]any{"isPublic": false}}})
	revision, _ := json.Marshal(map[string]any{"revision": map[string]any{"id": revisionID, "status": "pending", "verdict": "pending", "createdAt": createdAt}})
	if _, err := s.stateStore.DB.Exec(`INSERT INTO judge.submissions(parent_id,id,data,updated_at) VALUES('', $1, $2, $3)`, submissionID.String(), submission, createdAt); err != nil {
		t.Fatal(err)
	}
	if _, err := s.stateStore.DB.Exec(`INSERT INTO judge.revisions(parent_id,id,data,updated_at) VALUES($1, $2, $3, $4)`, submissionID.String(), revisionID.String(), revision, createdAt); err != nil {
		t.Fatal(err)
	}
	batchID, batchEntryID := uuid.New(), uuid.New()
	if _, err := s.stateStore.DB.Exec(`INSERT INTO judge.contest_batches(id,contest_id,owner_id,created_at,status,total_solutions,total_contestants,total_problems,skipped_count,problem_labels) VALUES($1,$2,$3,$4,'done',1,1,1,0,'["A"]'::jsonb)`, batchID, contest.ID.String(), userID, createdAt); err != nil {
		t.Fatal(err)
	}
	if _, err := s.stateStore.DB.Exec(`INSERT INTO judge.contest_batch_entries(id,batch_id,contestant,label,job_id,revision_id,testdata_revision_id,expected_case_ids,score_snapshot,status,verdict,score,max_score,submission_id,finished_at,cursor) VALUES($1,$2,'Alice','A',$3,$4,$5,'[]'::jsonb,'{}'::jsonb,'done','accepted',100,100,$6,$7,nextval('judge.contest_batch_log_cursor'))`, batchEntryID, batchID, uuid.New(), uuid.New(), uuid.New(), submissionID, createdAt); err != nil {
		t.Fatal(err)
	}
	ordinarySlug := "moderator-ordinary-" + uuid.NewString()[:8]
	ordinaryID, ordinaryRevisionID := uuid.New(), uuid.New()
	ordinarySubmission, _ := json.Marshal(map[string]any{"submission": map[string]any{"id": ordinaryID, "userId": userID, "problemId": uuid.Nil, "problemSlug": ordinarySlug, "problemTitle": "Ordinary submission fixture", "language": "cpp/17", "contestId": uuid.Nil, "currentRevisionId": ordinaryRevisionID, "createdAt": createdAt, "sharing": map[string]any{"isPublic": false}}})
	ordinaryRevision, _ := json.Marshal(map[string]any{"revision": map[string]any{"id": ordinaryRevisionID, "status": "pending", "verdict": "pending", "createdAt": createdAt}})
	if _, err := s.stateStore.DB.Exec(`INSERT INTO judge.submissions(parent_id,id,data,updated_at) VALUES('', $1, $2, $3)`, ordinaryID.String(), ordinarySubmission, createdAt); err != nil {
		t.Fatal(err)
	}
	if _, err := s.stateStore.DB.Exec(`INSERT INTO judge.revisions(parent_id,id,data,updated_at) VALUES($1, $2, $3, $4)`, ordinaryID.String(), ordinaryRevisionID.String(), ordinaryRevision, createdAt); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/admin/logs", "/admin/logs/settings", "/admin/submissions", "/admin/submissions/batches", "/admin/submissions/batches/" + batchID.String(), "/admin/submissions/batches/" + batchID.String() + "/log", "/admin/trash", "/admin/problems/trash", "/admin/users", "/admin/recaptcha", "/admin/translate/tasks"} {
		request(http.MethodGet, path, moderatorToken, nil, http.StatusForbidden)
		request(http.MethodGet, path, userToken, nil, http.StatusForbidden)
	}

	grant := func(target uuid.UUID, allow, deny, clear []string, want int) {
		t.Helper()
		request(http.MethodPost, "/admin/users/permissions", adminToken, map[string]any{
			"reason":  "moderator capability regression fixture",
			"updates": []any{map[string]any{"userId": target, "allow": allow, "deny": deny, "clear": clear}},
		}, want)
	}
	userMe := request(http.MethodGet, "/auth/me", userToken, nil, http.StatusOK)
	var userEnvelope struct {
		Data struct {
			AdminPermissions []string `json:"adminPermissions"`
		} `json:"data"`
	}
	if err := json.Unmarshal(userMe.Body.Bytes(), &userEnvelope); err != nil {
		t.Fatal(err)
	}
	if len(userEnvelope.Data.AdminPermissions) != 0 {
		t.Fatalf("invalid permission batches partially changed user capabilities: %v", userEnvelope.Data.AdminPermissions)
	}
	me := func(want []string) {
		t.Helper()
		r := request(http.MethodGet, "/auth/me", moderatorToken, nil, http.StatusOK)
		var envelope struct {
			Data struct {
				AdminPermissions []string `json:"adminPermissions"`
			} `json:"data"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(envelope.Data.AdminPermissions, want) {
			t.Fatalf("auth/me adminPermissions=%v want=%v", envelope.Data.AdminPermissions, want)
		}
	}
	me([]string{}) // The rejected mixed-role batch must not grant its first update.
	grant(moderatorID, []string{"admin.logs.view"}, nil, nil, http.StatusOK)
	me([]string{"admin.logs.view"})
	request(http.MethodGet, "/admin/logs", moderatorToken, nil, http.StatusOK)
	request(http.MethodGet, "/admin/logs/settings", moderatorToken, nil, http.StatusForbidden)
	request(http.MethodGet, "/admin/users", moderatorToken, nil, http.StatusForbidden)
	grant(moderatorID, nil, []string{"admin.logs.view"}, nil, http.StatusOK)
	me([]string{})
	request(http.MethodGet, "/admin/logs", moderatorToken, nil, http.StatusForbidden)
	grant(moderatorID, nil, nil, []string{"admin.logs.view"}, http.StatusOK)
	me([]string{})
	request(http.MethodGet, "/admin/logs", moderatorToken, nil, http.StatusForbidden)
	for _, capability := range []struct{ code, path string }{
		{"admin.submissions.view", "/admin/submissions"},
		{"admin.trash.manage", "/admin/trash?type=blogs"},
		{"admin.recaptcha.manage", "/admin/recaptcha"},
		{"admin.translate.manage", "/admin/translate/tasks"},
	} {
		grant(moderatorID, []string{capability.code}, nil, nil, http.StatusOK)
		me([]string{capability.code})
		request(http.MethodGet, capability.path, moderatorToken, nil, http.StatusOK)
		if capability.code == "admin.submissions.view" {
			batchList := request(http.MethodGet, "/admin/submissions/batches?q="+batchID.String(), moderatorToken, nil, http.StatusOK)
			batchDetail := request(http.MethodGet, "/admin/submissions/batches/"+batchID.String(), moderatorToken, nil, http.StatusOK)
			batchLog := request(http.MethodGet, "/admin/submissions/batches/"+batchID.String()+"/log?after=0", moderatorToken, nil, http.StatusOK)
			if !strings.Contains(batchList.Body.String(), batchID.String()) || !strings.Contains(batchDetail.Body.String(), "Alice") || strings.Contains(batchDetail.Body.String(), submissionID.String()) || strings.Contains(batchLog.Body.String(), submissionID.String()) || strings.Contains(batchDetail.Body.String(), `"submissionId"`) || strings.Contains(batchLog.Body.String(), `"submissionId"`) {
				t.Errorf("delegated batch metadata visibility or child-id redaction failed: list=%s detail=%s log=%s", batchList.Body.String(), batchDetail.Body.String(), batchLog.Body.String())
			}
			adminBatchDetail := request(http.MethodGet, "/admin/submissions/batches/"+batchID.String(), adminToken, nil, http.StatusOK)
			adminBatchLog := request(http.MethodGet, "/admin/submissions/batches/"+batchID.String()+"/log?after=0", adminToken, nil, http.StatusOK)
			if !strings.Contains(adminBatchDetail.Body.String(), submissionID.String()) || !strings.Contains(adminBatchLog.Body.String(), submissionID.String()) {
				t.Errorf("full administrator lost child submission IDs: detail=%s log=%s", adminBatchDetail.Body.String(), adminBatchLog.Body.String())
			}
			childDetail := request(http.MethodGet, "/submissions/"+submissionID.String(), moderatorToken, nil, http.StatusForbidden)
			_ = childDetail
			request(http.MethodGet, "/submissions?scope=all&problemSlug=judge-task", moderatorToken, nil, http.StatusForbidden)
			listing := request(http.MethodGet, "/admin/submissions?q="+contestSlug, moderatorToken, nil, http.StatusOK)
			if strings.Contains(listing.Body.String(), submissionID.String()) {
				t.Errorf("moderator can see active contest submission metadata: %s", listing.Body.String())
			}
			ordinary := request(http.MethodGet, "/admin/submissions?q="+ordinarySlug, moderatorToken, nil, http.StatusOK)
			var page struct {
				Data struct {
					Items []map[string]any `json:"items"`
				} `json:"data"`
			}
			if err := json.Unmarshal(ordinary.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
			if len(page.Data.Items) != 1 || page.Data.Items[0]["id"] != ordinaryID.String() {
				t.Errorf("zero contest UUID ordinary submission was not visible: %s", ordinary.Body.String())
			} else {
				item := page.Data.Items[0]
				for _, key := range []string{"sourceAvailable", "caseFilesAvailable", "canRejudge"} {
					if item[key] == true {
						t.Errorf("moderator submission list grants %s: %s", key, ordinary.Body.String())
					}
				}
			}
		}
		if capability.code == "admin.trash.manage" {
			trash := request(http.MethodGet, "/admin/trash?type=pastes", moderatorToken, nil, http.StatusOK)
			if !strings.Contains(trash.Body.String(), deletedPaste.ID.String()) {
				t.Errorf("delegated trash listing omitted deleted paste: %s", trash.Body.String())
			}
			request(http.MethodPost, "/admin/trash/pastes/"+deletedPaste.ID.String()+"/restore", moderatorToken, map[string]any{"reason": "moderator restored fixture", "expectedVersion": 1}, http.StatusOK)
			request(http.MethodGet, "/pastes/"+deletedPaste.ID.String(), userToken, nil, http.StatusOK)
		}
		if capability.code == "admin.recaptcha.manage" {
			current, err := s.recaptcha.Current(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			request(http.MethodPut, "/admin/recaptcha", moderatorToken, map[string]any{"enabled": recaptcha.Defaults(), "baseRevisionNo": current.RevisionNo, "reason": "delegated recaptcha policy regression"}, http.StatusOK)
		}
		grant(moderatorID, nil, nil, []string{capability.code}, http.StatusOK)
		me([]string{})
		request(http.MethodGet, capability.path, moderatorToken, nil, http.StatusForbidden)
		if capability.code == "admin.submissions.view" {
			for _, path := range []string{"/admin/submissions/batches", "/admin/submissions/batches/" + batchID.String(), "/admin/submissions/batches/" + batchID.String() + "/log"} {
				request(http.MethodGet, path, moderatorToken, nil, http.StatusForbidden)
			}
		}
	}

	// User management allows account state and password operations only for
	// ordinary accounts; it cannot manage roles, permissions, peer moderators,
	// or administrators.
	grant(moderatorID, []string{"admin.users.manage"}, nil, nil, http.StatusOK)
	me([]string{"admin.users.manage"})
	list := request(http.MethodGet, "/admin/users?q="+identity+"&page=1&pageSize=100", moderatorToken, nil, http.StatusOK)
	if !strings.Contains(list.Body.String(), userID.String()) || strings.Contains(list.Body.String(), adminID.String()) || strings.Contains(list.Body.String(), moderatorID.String()) {
		t.Errorf("moderator account list did not restrict privileged accounts: %s", list.Body.String())
	}
	request(http.MethodPatch, "/admin/users/"+userID.String(), moderatorToken, map[string]any{"isActive": false, "reason": "fixture suspend"}, http.StatusOK)
	request(http.MethodPatch, "/admin/users/"+userID.String(), moderatorToken, map[string]any{"isActive": true, "reason": "fixture reactivate"}, http.StatusOK)
	request(http.MethodPatch, "/admin/users/"+userID.String(), moderatorToken, map[string]any{"role": "moderator", "reason": "fixture role attempt"}, http.StatusForbidden)
	request(http.MethodPatch, "/admin/users/"+userID.String(), moderatorToken, map[string]any{"role": "admin", "reason": "fixture role attempt"}, http.StatusForbidden)
	newPassword := "moderator-reset-password"
	request(http.MethodPatch, "/admin/users/"+userID.String()+"/password", moderatorToken, map[string]any{"newPassword": newPassword, "reason": "ordinary account password reset"}, http.StatusOK)
	if _, _, err := s.auth.Login(userEmail, newPassword); err != nil {
		t.Errorf("moderator password reset did not update ordinary account: %v", err)
	}
	request(http.MethodPatch, "/admin/users/"+otherModID.String(), moderatorToken, map[string]any{"isActive": false, "reason": "fixture peer attempt"}, http.StatusForbidden)
	request(http.MethodPatch, "/admin/users/"+adminID.String(), moderatorToken, map[string]any{"isActive": false, "reason": "fixture admin attempt"}, http.StatusForbidden)
	request(http.MethodPatch, "/admin/users/"+secondAdminID.String()+"/password", moderatorToken, map[string]any{"newPassword": "replacement-password", "reason": "fixture admin attempt"}, http.StatusForbidden)
	// Even a real administrator must not turn an existing account into an admin.
	request(http.MethodPatch, "/admin/users/"+userID.String(), adminToken, map[string]any{"role": "admin", "reason": "forbid role escalation"}, http.StatusBadRequest)
	if !s.auth.IsAdmin(adminID) || s.auth.IsAdmin(userID) || s.auth.IsAdmin(moderatorID) {
		t.Fatal("account roles changed unexpectedly")
	}
	if err := s.auth.SetActive(moderatorID, false); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/admin/submissions/batches", "/admin/submissions/batches/" + batchID.String(), "/admin/submissions/batches/" + batchID.String() + "/log"} {
		request(http.MethodGet, path, moderatorToken, nil, http.StatusForbidden)
	}
}
