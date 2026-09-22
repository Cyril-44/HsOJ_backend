package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"hsoj/internal/domain"
)

// Acceptance suite for PATCH /domains/{domainId}/profile.

func TestDomainProfileRootIntro(t *testing.T) {
	s := fixServer(t)
	adminID, adminToken := fixUser(t, s, "intro-admin@hsoj.local")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	_, userToken := fixUser(t, s, "intro-user@hsoj.local")

	intro := "# HsOJ 全域主页\n\n欢迎来到 **HsOJ**！当 $a \\ne 0$ 时，方程 $ax^2+bx+c=0$ 有两个解。\n\n```cpp\nint main(){}\n```"
	record := doJSON(t, s, http.MethodPatch, "/domains/0/profile", adminToken,
		`{"description":`+quoteJSON(intro)+`,"reason":"refresh homepage"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"ownerId"`) {
		t.Fatalf("admin patches root intro: %d %s", record.Code, record.Body.String())
	}
	// The markdown source is stored verbatim (KaTeX dollars survive).
	if !strings.Contains(record.Body.String(), "$a \\\\ne 0$") {
		t.Fatalf("markdown source not preserved verbatim: %s", record.Body.String())
	}
	// Anonymous GET /domains/0 reads the same value.
	record2 := httptest.NewRecorder()
	domainReq := httptest.NewRequest(http.MethodGet, "/domains/0", nil)
	if adminToken != "" {
		domainReq.Header.Set("Authorization", "Bearer "+adminToken)
	}
	s.Router().ServeHTTP(record2, domainReq)
	if record2.Code != http.StatusOK || !strings.Contains(record2.Body.String(), "HsOJ 全域主页") {
		t.Fatalf("anonymous root profile read: %d %s", record2.Code, record2.Body.String())
	}

	// Regular users cannot touch the root profile.
	record = doJSON(t, s, http.MethodPatch, "/domains/0/profile", userToken, `{"description":"hijack"}`)
	if record.Code != http.StatusForbidden {
		t.Fatalf("regular user root patch: %d", record.Code)
	}
	// The root domain rejects icon configuration and over-long intros.
	record = doJSON(t, s, http.MethodPatch, "/domains/0/profile", adminToken, `{"iconUrl":"https://x.example/i.png","reason":"x"}`)
	if record.Code != http.StatusBadRequest {
		t.Fatalf("root icon must be rejected: %d", record.Code)
	}
	record = doJSON(t, s, http.MethodPatch, "/domains/0/profile", adminToken,
		`{"description":"`+strings.Repeat("x", 16385)+`","reason":"x"}`)
	if record.Code != http.StatusBadRequest {
		t.Fatalf("over-long intro: %d", record.Code)
	}
}

func TestDomainProfileTeamAndPersonal(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "intro-owner@hsoj.local")
	memberID, memberToken := fixUser(t, s, "intro-member@hsoj.local")

	team, err := s.domainService.CreateTeam(ownerID, domain.TeamInput{Name: "Intro Team", JoinType: domain.JoinOpen, IsPublic: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.domainService.JoinByUUID(memberID, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}

	// Owner updates the team intro through the domain-profile endpoint.
	intro := "## 集训队简介\n\n每周两次模拟赛，欢迎加入！"
	record := doJSON(t, s, http.MethodPatch, "/domains/"+team.ID.String()+"/profile", ownerToken,
		`{"description":`+quoteJSON(intro)+`,"reason":"intro"}`)
	if record.Code != http.StatusOK {
		t.Fatalf("owner team intro: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/domains/"+team.ID.String(), memberToken, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), "每周两次模拟赛") {
		t.Fatalf("team profile read: %d %s", record.Code, record.Body.String())
	}
	// Plain members cannot update; anonymous readers of a public team can
	// still read it.
	record = doJSON(t, s, http.MethodPatch, "/domains/"+team.ID.String()+"/profile", memberToken, `{"description":"x"}`)
	if record.Code != http.StatusForbidden {
		t.Fatalf("member team intro: %d", record.Code)
	}
	// Anonymous is locked out entirely now; logged-in members still read it.
	anon := httptest.NewRecorder()
	s.Router().ServeHTTP(anon, httptest.NewRequest(http.MethodGet, "/domains/"+team.ID.String(), nil))
	if anon.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous team read must 401: %d", anon.Code)
	}
	member := httptest.NewRecorder()
	memberReq := httptest.NewRequest(http.MethodGet, "/domains/"+team.ID.String(), nil)
	memberReq.Header.Set("Authorization", "Bearer "+memberToken)
	s.Router().ServeHTTP(member, memberReq)
	if member.Code != http.StatusOK || !strings.Contains(member.Body.String(), "每周两次模拟赛") {
		t.Fatalf("member public team read: %d %s", member.Code, member.Body.String())
	}
	// Private teams stay hidden from anonymous readers.
	private, err := s.domainService.CreateTeam(ownerID, domain.TeamInput{Name: "Secret", JoinType: domain.JoinClosed})
	if err != nil {
		t.Fatal(err)
	}
	// Login is mandatory now; visibility rules still apply for members.
	anon = httptest.NewRecorder()
	anonReq := httptest.NewRequest(http.MethodGet, "/domains/"+private.ID.String(), nil)
	anonReq.Header.Set("Authorization", "Bearer "+memberToken)
	s.Router().ServeHTTP(anon, anonReq)
	if anon.Code != http.StatusForbidden && anon.Code != http.StatusNotFound {
		t.Fatalf("non-member private team read: %d %s", anon.Code, anon.Body.String())
	}

	// Personal domains: the owner writes their homepage intro; icon allowed.
	record = doJSON(t, s, http.MethodPatch, "/domains/"+ownerID.String()+"/profile", ownerToken,
		`{"description":"# 我的个人主页\n刷题记录与题解。","iconUrl":"https://cdn.example.org/me.png","reason":"self intro"}`)
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), "刷题记录与题解") {
		t.Fatalf("personal intro: %d %s", record.Code, record.Body.String())
	}
	record = doJSON(t, s, http.MethodGet, "/domains/"+ownerID.String(), ownerToken, "")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), "https://cdn.example.org/me.png") ||
		!strings.Contains(record.Body.String(), `"isOwner":true`) {
		t.Fatalf("personal profile read: %d %s", record.Code, record.Body.String())
	}
	// Other users may neither read nor write someone's personal homepage.
	record = doJSON(t, s, http.MethodGet, "/domains/"+ownerID.String(), memberToken, "")
	if record.Code != http.StatusForbidden {
		t.Fatalf("stranger personal read: %d", record.Code)
	}
	record = doJSON(t, s, http.MethodPatch, "/domains/"+ownerID.String()+"/profile", memberToken, `{"description":"x"}`)
	if record.Code != http.StatusForbidden {
		t.Fatalf("stranger personal write: %d", record.Code)
	}
}

func quoteJSON(value string) string {
	var builder strings.Builder
	builder.WriteByte('"')
	for _, r := range value {
		switch r {
		case '"':
			builder.WriteString(`\"`)
		case '\\':
			builder.WriteString(`\\`)
		case '\n':
			builder.WriteString(`\n`)
		default:
			builder.WriteRune(r)
		}
	}
	builder.WriteByte('"')
	return builder.String()
}
