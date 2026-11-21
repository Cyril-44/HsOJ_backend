package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	teamModel "hsoj/internal/team"
)

// Acceptance suite for team profile history and the separate site homepage.

func TestSiteHomepageIntro(t *testing.T) {
	s := fixServer(t)
	adminID, adminToken := fixUser(t, s, "intro-admin@hsoj.local")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	_, userToken := fixUser(t, s, "intro-user@hsoj.local")

	intro := "# HsOJ 全域主页\n\n欢迎来到 **HsOJ**！当 $a \\ne 0$ 时，方程 $ax^2+bx+c=0$ 有两个解。\n\n```cpp\nint main(){}\n```"
	record := doJSON(t, s, http.MethodPatch, "/admin/site-pages/home", adminToken,
		`{"description":`+quoteJSON(intro)+`,"reason":"refresh homepage"}`)
	if record.Code != http.StatusOK || strings.Contains(record.Body.String(), `"ownerId"`) {
		t.Fatalf("admin patches site intro without a synthetic owner: %d %s", record.Code, record.Body.String())
	}
	// The markdown source is stored verbatim (KaTeX dollars survive).
	if !strings.Contains(record.Body.String(), "$a \\\\ne 0$") {
		t.Fatalf("markdown source not preserved verbatim: %s", record.Body.String())
	}
	// Anonymous site homepage reads the same value.
	record2 := httptest.NewRecorder()
	s.Router().ServeHTTP(record2, httptest.NewRequest(http.MethodGet, "/site-pages/home", nil))
	if record2.Code != http.StatusOK || !strings.Contains(record2.Body.String(), "HsOJ 全域主页") || strings.Contains(record2.Body.String(), `"teamId"`) {
		t.Fatalf("anonymous site homepage read: %d %s", record2.Code, record2.Body.String())
	}

	// Regular users cannot edit site homepage.
	record = doJSON(t, s, http.MethodPatch, "/admin/site-pages/home", userToken, `{"description":"hijack"}`)
	if record.Code != http.StatusForbidden {
		t.Fatalf("regular user site homepage patch: %d", record.Code)
	}
	// The site homepage rejects profile-only fields and over-long intros.
	record = doJSON(t, s, http.MethodPatch, "/admin/site-pages/home", adminToken, `{"iconUrl":"https://x.example/i.png","reason":"x"}`)
	if record.Code != http.StatusBadRequest {
		t.Fatalf("site icon field must be rejected: %d", record.Code)
	}
	record = doJSON(t, s, http.MethodPatch, "/admin/site-pages/home", adminToken,
		`{"description":"`+strings.Repeat("x", 16385)+`","reason":"x"}`)
	if record.Code != http.StatusBadRequest {
		t.Fatalf("over-long intro: %d", record.Code)
	}
}

func TestDomainProfileTeamAndPersonal(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "intro-owner@hsoj.local")
	memberID, memberToken := fixUser(t, s, "intro-member@hsoj.local")

	team, err := s.teamService.CreateTeam(ownerID, teamModel.TeamInput{Name: "Intro Team", JoinType: teamModel.JoinOpen, IsPublic: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.teamService.JoinByUUID(memberID, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}

	// Owner updates the team profile through its dedicated route.
	intro := "## 集训队简介\n\n每周两次模拟赛，欢迎加入！"
	record := doJSON(t, s, http.MethodPatch, "/teams/"+team.ID.String()+"/profile", ownerToken,
		`{"description":`+quoteJSON(intro)+`,"reason":"intro"}`)
	if record.Code != http.StatusOK {
		t.Fatalf("owner team intro: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/teams/"+team.ID.String(), memberToken, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), "每周两次模拟赛") {
		t.Fatalf("team profile read: %d %s", record.Code, record.Body.String())
	}
	// Plain members cannot update; anonymous readers of a public team can
	// still read it.
	record = doJSON(t, s, http.MethodPatch, "/teams/"+team.ID.String()+"/profile", memberToken, `{"description":"x","reason":"unauthorized profile edit"}`)
	if record.Code != http.StatusForbidden {
		t.Fatalf("member team intro: %d", record.Code)
	}
	// Anonymous is locked out entirely now; logged-in members still read it.
	anon := httptest.NewRecorder()
	s.Router().ServeHTTP(anon, httptest.NewRequest(http.MethodGet, "/teams/"+team.ID.String(), nil))
	if anon.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous team read must 401: %d", anon.Code)
	}
	member := httptest.NewRecorder()
	memberReq := httptest.NewRequest(http.MethodGet, "/teams/"+team.ID.String(), nil)
	memberReq.Header.Set("Authorization", "Bearer "+memberToken)

	s.Router().ServeHTTP(member, memberReq)
	if member.Code != http.StatusOK || !strings.Contains(member.Body.String(), "每周两次模拟赛") {
		t.Fatalf("member public team read: %d %s", member.Code, member.Body.String())
	}
	// Private teams stay hidden from anonymous readers.
	private, err := s.teamService.CreateTeam(ownerID, teamModel.TeamInput{Name: "Secret", JoinType: teamModel.JoinClosed})
	if err != nil {
		t.Fatal(err)
	}
	// Login is mandatory now; visibility rules still apply for members.
	anon = httptest.NewRecorder()
	anonReq := httptest.NewRequest(http.MethodGet, "/teams/"+private.ID.String(), nil)
	anonReq.Header.Set("Authorization", "Bearer "+memberToken)

	s.Router().ServeHTTP(anon, anonReq)
	if anon.Code != http.StatusForbidden && anon.Code != http.StatusNotFound {
		t.Fatalf("non-member private team read: %d %s", anon.Code, anon.Body.String())
	}

}

func quoteJSON(value string) string { raw, _ := json.Marshal(value); return string(raw) }
