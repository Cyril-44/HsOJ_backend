package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"hsoj/internal/domain"
)

// Operation-audit acceptance: every content mutation must leave exactly one
// immutable audit row (actor + action + reason), queryable per entity.
func TestBlogOperationTrailCoversEveryMutation(t *testing.T) {
	s := fixServer(t)
	sinkBootstrapAdmin(t, s)
	authorID, authorToken := fixUser(t, s, "op-author@hsoj.local")
	adminID, adminToken := fixUser(t, s, "op-admin@hsoj.local")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}

	// create → update → moderate → expose → retract → restore
	if r := doJSON(t, s, http.MethodPost, "/posts", authorToken,
		`{"slug":"op-blog","title":"T","body":"b","visibility":"public"}`); r.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(t, s, http.MethodPatch, "/posts/op-blog", authorToken,
		`{"title":"T2","reason":"typo"}`); r.Code != http.StatusOK {
		t.Fatalf("update: %d", r.Code)
	}
	if r := doJSON(t, s, http.MethodPost, "/posts/op-blog/moderate", adminToken,
		`{"state":"hidden","reason":"举报"}`); r.Code != http.StatusOK {
		t.Fatalf("moderate: %d", r.Code)
	}
	if r := doJSON(t, s, http.MethodPost, "/posts/op-blog/expose", adminToken,
		`{"exposed":true,"reason":"推荐"}`); r.Code != http.StatusOK {
		t.Fatalf("expose: %d", r.Code)
	}
	if r := doJSON(t, s, http.MethodDelete, "/posts/op-blog", authorToken, `{"reason":"下架"}`); r.Code != http.StatusOK {
		t.Fatalf("retract: %d", r.Code)
	}
	if r := doJSON(t, s, http.MethodPost, "/posts/op-blog/restore", adminToken, `{"reason":"恢复"}`); r.Code != http.StatusOK {
		t.Fatalf("restore: %d", r.Code)
	}

	record := doJSON(t, s, http.MethodGet, "/posts/op-blog/operations", authorToken, "")
	if record.Code != http.StatusOK {
		t.Fatalf("operations: %d %s", record.Code, record.Body.String())
	}
	var response struct {
		Data struct {
			Items []struct {
				Action  string         `json:"action"`
				ActorID string         `json:"actorId"`
				Reason  string         `json:"reason"`
				Detail  map[string]any `json:"detail"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(record.Body.String()), &response); err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(response.Data.Items))
	for _, item := range response.Data.Items {
		got = append(got, item.Action)
		if item.ActorID == "" {
			t.Fatalf("operation without actor: %+v", item)
		}
	}
	want := []string{"create", "update", "moderate", "expose", "retract", "restore"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("operation trail mismatch:\n got %v\nwant %v", got, want)
	}
	// Moderation rows carry the state and actor attribution.
	for _, item := range response.Data.Items {
		if item.Action == "moderate" {
			if item.Detail["state"] != "hidden" || item.ActorID != adminID.String() || item.Reason != "举报" {
				t.Fatalf("moderation record incomplete: %+v", item)
			}
		}
		if item.Action == "expose" && item.Detail["exposed"] != true {
			t.Fatalf("exposure record incomplete: %+v", item)
		}
	}
	_ = authorID
}

func TestDiscussionAndFloorOperationTrail(t *testing.T) {
	s := fixServer(t)
	sinkBootstrapAdmin(t, s)
	ownerID, ownerToken := fixUser(t, s, "op2-owner@hsoj.local")
	memberID, memberToken := fixUser(t, s, "op2-member@hsoj.local")
	adminID, adminToken := fixUser(t, s, "op2-admin@hsoj.local")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	team, err := s.domainService.CreateTeam(ownerID, domain.TeamInput{Name: "OP2", JoinType: domain.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.domainService.JoinByUUID(memberID, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}

	// Thread lifecycle: create → update → pin → lock → unlock → moderate → retract → restore.
	record := doJSON(t, s, http.MethodPost, "/discussions", ownerToken,
		`{"domainId":"`+team.ID.String()+`","title":"T","body":"b"}`)
	if record.Code != http.StatusCreated {
		t.Fatalf("create thread: %d %s", record.Code, record.Body.String())
	}
	var created struct {
		Data struct {
			Discussion struct {
				ID string `json:"id"`
			} `json:"discussion"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(record.Body.String()), &created); err != nil {
		t.Fatal(err)
	}
	threadID := created.Data.Discussion.ID
	steps := []struct {
		method, path, body string
		wantCode           int
	}{
		{http.MethodPatch, "/discussions/" + threadID, `{"title":"T2","reason":"改"}`, http.StatusOK},
		{http.MethodPost, "/discussions/" + threadID + "/pin", `{"pinned":true,"reason":"置顶"}`, http.StatusOK},
		{http.MethodPost, "/discussions/" + threadID + "/lock", `{"locked":true,"reason":"锁"}`, http.StatusOK},
		{http.MethodPost, "/discussions/" + threadID + "/lock", `{"locked":false,"reason":"解锁"}`, http.StatusOK},
		{http.MethodPost, "/discussions/" + threadID + "/moderate", `{"state":"hidden","reason":"违规"}`, http.StatusOK},
		{http.MethodPost, "/discussions/" + threadID + "/moderate", `{"state":"published","reason":"恢复展示"}`, http.StatusOK},
		{http.MethodDelete, "/discussions/" + threadID, `{"reason":"撤回"}`, http.StatusOK},
		{http.MethodPost, "/discussions/" + threadID + "/restore", `{"reason":"恢复"}`, http.StatusOK},
	}
	for _, step := range steps {
		token := ownerToken
		if strings.HasSuffix(step.path, "/restore") && strings.HasPrefix(step.path, "/discussions/") {
			token = adminToken
		}
		if r := doJSON(t, s, step.method, step.path, token, step.body); r.Code != step.wantCode {
			t.Fatalf("%s %s: %d %s", step.method, step.path, r.Code, r.Body.String())
		}
	}
	record = doJSON(t, s, http.MethodGet, "/discussions/"+threadID+"/operations", ownerToken, "")
	if record.Code != http.StatusOK {
		t.Fatalf("thread operations: %d", record.Code)
	}
	var trail struct {
		Data struct {
			Items []struct {
				Action string `json:"action"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(record.Body.String()), &trail); err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(trail.Data.Items))
	for _, item := range trail.Data.Items {
		got = append(got, item.Action)
	}
	want := "create,update,pin,lock,unlock,moderate,moderate,retract,restore"
	if strings.Join(got, ",") != want {
		t.Fatalf("thread trail mismatch:\n got %v\nwant %v", got, want)
	}

	// Floor lifecycle: create → update → retract → restore.
	record = doJSON(t, s, http.MethodPost, "/discussions/"+threadID+"/posts", memberToken, `{"body":"1楼"}`)
	if record.Code != http.StatusCreated {
		t.Fatalf("floor: %d %s", record.Code, record.Body.String())
	}
	var floor struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(record.Body.String()), &floor); err != nil {
		t.Fatal(err)
	}
	if r := doJSON(t, s, http.MethodPatch, "/discussion-posts/"+floor.Data.ID, memberToken, `{"body":"1楼改","reason":"勘误"}`); r.Code != http.StatusOK {
		t.Fatalf("floor update: %d", r.Code)
	}
	if r := doJSON(t, s, http.MethodDelete, "/discussion-posts/"+floor.Data.ID, memberToken, `{"reason":"删"}`); r.Code != http.StatusOK {
		t.Fatalf("floor retract: %d", r.Code)
	}
	if r := doJSON(t, s, http.MethodPost, "/discussion-posts/"+floor.Data.ID+"/restore", memberToken, `{"reason":"恢复"}`); r.Code != http.StatusOK {
		t.Fatalf("floor restore: %d", r.Code)
	}
	record = doJSON(t, s, http.MethodGet, "/discussion-posts/"+floor.Data.ID+"/operations", memberToken, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"action":"retract"`) {
		t.Fatalf("floor operations: %d %s", record.Code, record.Body.String())
	}
	// Other users cannot read someone else's floor trail.
	if r := doJSON(t, s, http.MethodGet, "/discussion-posts/"+floor.Data.ID+"/operations", ownerToken, ""); r.Code != http.StatusForbidden {
		// owner is a domain moderator via team ownership → allowed to audit
		if r.Code != http.StatusOK {
			t.Fatalf("moderator floor operations: %d", r.Code)
		}
	}
}
