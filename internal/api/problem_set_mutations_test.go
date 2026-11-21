package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
	"hsoj/internal/problem"
	teamModel "hsoj/internal/team"
)

func TestSQLProblemSetMutations(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "set-mutations-a", JWTRefreshSecret: "set-mutations-r"})
	closeFixture(t, s)
	sinkBootstrapAdmin(t, s)
	ownerID, ownerToken := fixUser(t, s, uuid.NewString()+"@example.test")
	viewerID, viewerToken := fixUser(t, s, uuid.NewString()+"@example.test")
	outsiderID, outsiderToken := fixUser(t, s, uuid.NewString()+"@example.test")

	makeProblem := func(owner uuid.UUID, slug string, public bool) uuid.UUID {
		t.Helper()
		created, err := s.problemService.CreateProblem(owner, problem.ProblemInput{
			Slug: slug, Branches: []problem.LocalizedContent{{Branch: "en-US", Title: slug}},
			TypeCode: "traditional", TimeLimitMS: 1000, MemoryLimitKB: 262144,
			Grants: testProblemGrants(public, uuid.Nil),
		})
		if err != nil {
			t.Fatal(err)
		}
		if public {
			if _, err := publishStatement(s.problemService, owner, slug, created.CurrentRevision.ID, "publish set fixture"); err != nil {
				t.Fatal(err)
			}
		}
		return created.ID
	}
	// Seed enough matching dictionary entries to exercise the server page
	// boundary and verify that q applies before pagination.
	tagSlug := "tag-page-" + uuid.NewString()[:8]
	makeProblem(ownerID, tagSlug, false)
	tagPrefix := "rare-" + uuid.NewString()[:8]
	tagNames := make([]string, 11)
	for i := range tagNames {
		tagNames[i] = fmt.Sprintf("%s-%02d", tagPrefix, i)
	}
	if _, err := s.problemService.ProblemMetaUpdateRequest(ownerID, tagSlug, problem.ProblemMetaUpdate{Tags: &tagNames}); err != nil {
		t.Fatalf("seed paged tags: %v", err)
	}
	tagPage := func(page int) (items []problem.Tag, hasMore bool) {
		t.Helper()
		response := doJSON(t, s, http.MethodGet, fmt.Sprintf("/problems/catalog/tags?q=%s&limit=5&page=%d", tagPrefix, page), ownerToken, "")
		if response.Code != http.StatusOK {
			t.Fatalf("tag page %d: %d %s", page, response.Code, response.Body.String())
		}
		var envelope struct {
			Data struct {
				Items   []problem.Tag `json:"items"`
				HasMore bool          `json:"hasMore"`
			} `json:"data"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		return envelope.Data.Items, envelope.Data.HasMore
	}
	firstTags, firstHasMore := tagPage(1)
	secondTags, secondHasMore := tagPage(2)
	if len(firstTags) != 5 || !firstHasMore || len(secondTags) != 5 || !secondHasMore {
		t.Fatalf("tag pagination: page1=%d more=%v page2=%d more=%v", len(firstTags), firstHasMore, len(secondTags), secondHasMore)
	}
	seenTags := map[uuid.UUID]bool{}
	for _, tag := range append(firstTags, secondTags...) {
		if !strings.Contains(strings.ToLower(tag.Name), tagPrefix) || seenTags[tag.ID] {
			t.Fatalf("tag search leaked or duplicated entry: %+v", tag)
		}
		seenTags[tag.ID] = true
	}
	if len(seenTags) != 10 {
		t.Fatalf("tag pages returned %d unique matches", len(seenTags))
	}
	thirdTags, thirdHasMore := tagPage(3)
	if len(thirdTags) != 1 || thirdHasMore || seenTags[thirdTags[0].ID] {
		t.Fatalf("tag final page: %+v hasMore=%v", thirdTags, thirdHasMore)
	}
	invalidGlobalTeam := doJSON(t, s, http.MethodPost, "/problem-sets", ownerToken,
		`{"name":"Invalid global subject","description":"","isPublic":false,"teamId":"00000000-0000-0000-0000-000000000000"}`)
	if invalidGlobalTeam.Code != http.StatusForbidden {
		t.Fatalf("global domain accepted as team subject: %d %s", invalidGlobalTeam.Code, invalidGlobalTeam.Body.String())
	}
	firstProblem := makeProblem(ownerID, "set-visible-"+uuid.NewString()[:8], true)
	secondProblem := makeProblem(ownerID, "set-visible-"+uuid.NewString()[:8], true)
	hiddenProblem := makeProblem(outsiderID, "set-private-"+uuid.NewString()[:8], false)

	create := doJSON(t, s, http.MethodPost, "/problem-sets", ownerToken,
		`{"name":"Collection","description":"initial","isPublic":true}`)
	if create.Code != http.StatusCreated {
		t.Fatalf("create set: %d %s", create.Code, create.Body.String())
	}
	var created struct {
		Data struct {
			ID      string `json:"id"`
			Version int    `json:"version"`
		} `json:"data"`
	}
	if err := json.Unmarshal(create.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	setID, err := uuid.Parse(created.Data.ID)
	if err != nil || created.Data.Version != 1 {
		t.Fatalf("create response: %+v (%v)", created.Data, err)
	}
	patchPath := "/problem-sets/" + setID.String()
	if got := doJSON(t, s, http.MethodPatch, patchPath, outsiderToken, `{"expectedVersion":1,"name":"stolen"}`); got.Code != http.StatusForbidden {
		t.Fatalf("outsider mutation: %d %s", got.Code, got.Body.String())
	}
	if got := doJSON(t, s, http.MethodPatch, patchPath, ownerToken, fmt.Sprintf(`{"expectedVersion":1,"addProblemId":%q}`, firstProblem)); got.Code != http.StatusOK {
		t.Fatalf("add first problem: %d %s", got.Code, got.Body.String())
	}
	// A settings-only revision must copy all entries, even if the caller cannot
	// see one. Direct SQL seeds a hidden entry to exercise preservation.
	if _, err := s.stateStore.DB.Exec(`INSERT INTO problem.set_revision_entries(set_id,version,ordinal,problem_id) VALUES($1,2,1,$2),($1,2,2,$3)`, setID, secondProblem, hiddenProblem); err != nil {
		t.Fatal(err)
	}
	metadata := doJSON(t, s, http.MethodPatch, patchPath, ownerToken, `{"expectedVersion":2,"description":"updated"}`)
	if metadata.Code != http.StatusOK {
		t.Fatalf("metadata patch: %d %s", metadata.Code, metadata.Body.String())
	}
	assertSetEntries(t, s, setID, 3, firstProblem, secondProblem, hiddenProblem)

	// Two requests based on the same head serialize on the set row. Exactly one
	// appends; the other observes the stale version and conflicts.
	start := make(chan struct{})
	codes := make(chan int, 2)
	var wg sync.WaitGroup
	for _, desc := range []string{"writer A", "writer B"} {
		wg.Add(1)
		go func(description string) {
			defer wg.Done()
			<-start
			response := doJSON(t, s, http.MethodPatch, patchPath, ownerToken,
				fmt.Sprintf(`{"expectedVersion":3,"description":%q}`, description))
			codes <- response.Code
		}(desc)
	}
	close(start)
	wg.Wait()
	close(codes)
	ok, conflict := 0, 0
	for code := range codes {
		if code == http.StatusOK {
			ok++
		}
		if code == http.StatusConflict {
			conflict++
		}
	}
	if ok != 1 || conflict != 1 {
		t.Fatalf("concurrent expectedVersion writes: success=%d conflict=%d", ok, conflict)
	}

	// Add and remove create distinct revisions, then restore copies the selected
	// immutable snapshot and leaves every historical row intact.
	if got := doJSON(t, s, http.MethodPatch, patchPath, ownerToken, fmt.Sprintf(`{"expectedVersion":4,"addProblemId":%q}`, secondProblem)); got.Code != http.StatusOK {
		t.Fatalf("duplicate add should be idempotent: %d %s", got.Code, got.Body.String())
	}
	if got := doJSON(t, s, http.MethodPatch, patchPath, ownerToken, fmt.Sprintf(`{"expectedVersion":4,"removeProblemId":%q}`, firstProblem)); got.Code != http.StatusOK {
		t.Fatalf("remove first problem: %d %s", got.Code, got.Body.String())
	}
	if got := doJSON(t, s, http.MethodPatch, patchPath, ownerToken, fmt.Sprintf(`{"expectedVersion":5,"addProblemId":%q}`, secondProblem)); got.Code != http.StatusOK {
		t.Fatalf("no-op duplicate add unexpectedly failed: %d %s", got.Code, got.Body.String())
	}
	if got := doJSON(t, s, http.MethodPatch, patchPath, ownerToken, fmt.Sprintf(`{"expectedVersion":5,"addProblemId":%q}`, firstProblem)); got.Code != http.StatusOK {
		t.Fatalf("re-add first problem: %d %s", got.Code, got.Body.String())
	}
	// The head is version 6; restoring version 3 creates version 7 with the
	// ordered pair from version 3.
	restore := doJSON(t, s, http.MethodPost, patchPath+"/history/3/restore", ownerToken, `{"expectedVersion":6}`)
	if restore.Code != http.StatusOK {
		t.Fatalf("restore set history: %d %s", restore.Code, restore.Body.String())
	}
	assertSetEntries(t, s, setID, 7, firstProblem, secondProblem, hiddenProblem)
	var revisions int
	if err := s.stateStore.DB.QueryRow(`SELECT count(*) FROM problem.set_revisions WHERE set_id=$1`, setID).Scan(&revisions); err != nil || revisions != 7 {
		t.Fatalf("immutable revisions: count=%d err=%v", revisions, err)
	}
	if got := doJSON(t, s, http.MethodPatch, patchPath, ownerToken, `{"expectedVersion":6,"name":"stale"}`); got.Code != http.StatusConflict {
		t.Fatalf("stale write after restore: %d %s", got.Code, got.Body.String())
	}

	// Team members can edit the team's collection. Problem visibility remains
	// independently checked and does not reveal whether a hidden UUID is present.
	team, err := s.teamService.CreateTeam(ownerID, teamModel.TeamInput{Name: "Set team " + uuid.NewString(), JoinType: teamModel.JoinClosed})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.teamService.ChangeMemberRole(ownerID, team.ID, viewerID, teamModel.RoleMember); err != nil {
		t.Fatal(err)
	}
	teamSet := doJSON(t, s, http.MethodPost, "/problem-sets", ownerToken,
		fmt.Sprintf(`{"name":"Team set","description":"","isPublic":false,"teamId":%q}`, team.ID))
	if teamSet.Code != http.StatusCreated {
		t.Fatalf("create team set: %d %s", teamSet.Code, teamSet.Body.String())
	}
	var teamCreated struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(teamSet.Body.Bytes(), &teamCreated); err != nil {
		t.Fatal(err)
	}
	teamSetID, err := uuid.Parse(teamCreated.Data.ID)
	if err != nil {
		t.Fatal(err)
	}
	// A public team set is readable by logged-in outsiders but remains
	// editable/score-visible only to current team members.
	publicTeamSet := doJSON(t, s, http.MethodPost, "/problem-sets", ownerToken, fmt.Sprintf(`{"name":"Public team set","description":"","isPublic":true,"teamId":%q}`, team.ID))
	if publicTeamSet.Code != http.StatusCreated {
		t.Fatalf("public team set: %d %s", publicTeamSet.Code, publicTeamSet.Body.String())
	}
	var publicSet struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err = json.Unmarshal(publicTeamSet.Body.Bytes(), &publicSet); err != nil {
		t.Fatal(err)
	}
	publicSetID, err := uuid.Parse(publicSet.Data.ID)
	if err != nil {
		t.Fatal(err)
	}
	publicDetail := doJSON(t, s, http.MethodGet, "/problem-sets/"+publicSetID.String(), outsiderToken, "")
	if publicDetail.Code != http.StatusOK || !strings.Contains(publicDetail.Body.String(), `"canEdit":false`) || !strings.Contains(publicDetail.Body.String(), `"canViewScores":false`) {
		direct, directErr := problemSetMetadata(t.Context(), s.stateStore.DB, publicSetID, outsiderID)
		t.Fatalf("public team outsider metadata: %d %s id=%s direct=%+v err=%v", publicDetail.Code, publicDetail.Body.String(), publicSetID, direct, directErr)
	}
	publicList := doJSON(t, s, http.MethodGet, "/problem-sets?scope=public&page=1&pageSize=100", outsiderToken, "")
	if publicList.Code != http.StatusOK || !strings.Contains(publicList.Body.String(), publicSetID.String()) || !strings.Contains(publicList.Body.String(), `"teamName":"`) {
		t.Fatalf("public team directory: %d %s", publicList.Code, publicList.Body.String())
	}
	searchList := doJSON(t, s, http.MethodGet, "/problem-sets?scope=public&q=%20TEAM%20&page=1&pageSize=100", outsiderToken, "")
	if searchList.Code != http.StatusOK || !strings.Contains(searchList.Body.String(), publicSetID.String()) {
		t.Fatalf("case-insensitive problem-set search: %d %s", searchList.Code, searchList.Body.String())
	}
	isolatedSearch := doJSON(t, s, http.MethodGet, "/problem-sets?scope=mine&q=TEAM&page=1&pageSize=100", outsiderToken, "")
	if isolatedSearch.Code != http.StatusOK || strings.Contains(isolatedSearch.Body.String(), publicSetID.String()) {
		t.Fatalf("problem-set search escaped scope: %d %s", isolatedSearch.Code, isolatedSearch.Body.String())
	}
	if badSearch := doJSON(t, s, http.MethodGet, "/problem-sets?q="+strings.Repeat("a", 201), outsiderToken, ""); badSearch.Code != http.StatusBadRequest {
		t.Fatalf("oversized problem-set search accepted: %d %s", badSearch.Code, badSearch.Body.String())
	}
	mineList := doJSON(t, s, http.MethodGet, "/problem-sets?scope=mine&page=1&pageSize=100", outsiderToken, "")
	if mineList.Code != http.StatusOK || strings.Contains(mineList.Body.String(), publicSetID.String()) {
		t.Fatalf("mine directory leaked team set: %d %s", mineList.Code, mineList.Body.String())
	}
	if _, err := s.stateStore.DB.Exec(`INSERT INTO problem.set_revision_entries(set_id,version,ordinal,problem_id) VALUES($1,1,0,$2)`, teamSetID, hiddenProblem); err != nil {
		t.Fatal(err)
	}
	teamPatchPath := "/problem-sets/" + teamSetID.String()
	for _, operation := range []string{"addProblemId", "removeProblemId"} {
		var errorBodies []string
		for _, problemID := range []uuid.UUID{hiddenProblem, uuid.New()} {
			response := doJSON(t, s, http.MethodPatch, teamPatchPath, viewerToken,
				fmt.Sprintf(`{"expectedVersion":1,"%s":%q}`, operation, problemID))
			if response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), `"code":"not_found"`) {
				t.Fatalf("%s hidden/absent id %s: %d %s", operation, problemID, response.Code, response.Body.String())
			}
			var envelope struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
				t.Fatal(err)
			}
			errorBodies = append(errorBodies, envelope.Error.Code+":"+envelope.Error.Message)
		}
		if errorBodies[0] != errorBodies[1] {
			t.Fatalf("%s disclosed whether inaccessible id exists: hidden=%s absent=%s", operation, errorBodies[0], errorBodies[1])
		}
	}
}

func assertSetEntries(t *testing.T, s *Server, setID uuid.UUID, version int, expected ...uuid.UUID) {
	t.Helper()
	rows, err := s.stateStore.DB.Query(`SELECT problem_id FROM problem.set_revision_entries WHERE set_id=$1 AND version=$2 ORDER BY ordinal`, setID, version)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		got = append(got, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(expected) {
		t.Fatalf("set %s version %d entries=%v want=%v", setID, version, got, expected)
	}
	for i := range got {
		if got[i] != expected[i] {
			t.Fatalf("set %s version %d entries=%v want=%v", setID, version, got, expected)
		}
	}
}
