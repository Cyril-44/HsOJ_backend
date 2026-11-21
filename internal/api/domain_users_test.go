package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	teamModel "hsoj/internal/team"
)

// 域用户目录：团队成员 + q 搜索 + offset 分页；非成员拒绝。
func TestDomainUsersSearchPagination(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "du-owner@hsoj.local")
	_, outsiderToken := fixUser(t, s, "du-outsider@hsoj.local")

	team, err := s.teamService.CreateTeam(ownerID, teamModel.TeamInput{Name: "du-team", JoinType: teamModel.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		member, _, registerErr := s.auth.Register(fmt.Sprintf("du-member-%d@hsoj.local", i), "password1234", fmt.Sprintf("Member %d", i))
		if registerErr != nil {
			t.Fatal(registerErr)
		}
		memberID := member.ID
		outcome, err := s.teamService.JoinByUUID(memberID, team.ID, "", "")
		if err != nil || outcome.Status != "joined" {
			t.Fatalf("member %d join: %v %+v", i, err, outcome)
		}
	}

	get := func(token, query string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, "/teams/"+team.ID.String()+"/users"+query, nil)
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		record := httptest.NewRecorder()

		s.Router().ServeHTTP(record, request)
		return record
	}

	// 全量：owner + 5 成员；分页 pageSize=3 → 第 1 页 3 条、total 6。
	record := get(ownerToken, "?page=1&pageSize=3")
	if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), `"total":6`) {
		t.Fatalf("page1: %d %s", record.Code, record.Body.String())
	}
	if strings.Count(record.Body.String(), `"userId"`) != 3 {
		t.Fatalf("page1 must carry 3 rows: %s", record.Body.String())
	}
	record = get(ownerToken, "?page=2&pageSize=3")
	if !strings.Contains(record.Body.String(), `"total":6`) || strings.Count(record.Body.String(), `"userId"`) != 3 {
		t.Fatalf("page2: %s", record.Body.String())
	}
	record = get(ownerToken, "?page=3&pageSize=3")
	if strings.Count(record.Body.String(), `"userId"`) != 0 {
		t.Fatalf("page3 must be empty: %s", record.Body.String())
	}

	// q 搜索：显示名/邮箱子串。
	record = get(ownerToken, "?q=Member%204")
	if !strings.Contains(record.Body.String(), `"total":1`) {
		t.Fatalf("search hit: %s", record.Body.String())
	}
	record = get(ownerToken, "?q=no-such-user")
	if !strings.Contains(record.Body.String(), `"total":0`) {
		t.Fatalf("search miss: %s", record.Body.String())
	}

	// 非成员（非平台管理员）拒绝。
	if record := get(outsiderToken, ""); record.Code != http.StatusForbidden {
		t.Fatalf("outsider must be rejected: %d", record.Code)
	}
}
