package problem

import (
	"context"
	"encoding/json"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"

	"hsoj/internal/auth"
	"hsoj/internal/store"
	teamModel "hsoj/internal/team"
)

// This fixture is intentionally SQL-sized: many historical revisions and ACL
// entries must not turn the first page into a full statement/history load.
func TestSQLWorkspaceDirectoryScale(t *testing.T) {
	dsn := os.Getenv("UNIFIED_MODEL_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires isolated current-schema database")
	}
	database, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer database.DB.Close()
	accounts := auth.New("scale-access", "scale-refresh", time.Minute, 30*24*time.Hour)
	if err := accounts.UseDatabase(database.DB); err != nil {
		t.Fatal(err)
	}
	register := func(name string) auth.User {
		u, _, err := accounts.Register(uuid.NewString()+"@scale.example", "password1234", name)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	owner, reader := register("Scale Owner"), register("Scale Reader")
	domains := teamModel.NewService(accounts)
	if err := domains.UseDatabase(database.DB); err != nil {
		t.Fatal(err)
	}
	service := NewService()
	if err := service.UseDatabase(database.DB); err != nil {
		t.Fatal(err)
	}
	bank := uuid.New()
	prefix := "scale-" + uuid.NewString()[:8]
	tx, err := database.DB.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	bankData, _ := json.Marshal(Bank{ID: bank, Slug: prefix, DisplayName: "Scale", Kind: BankKindLocal})
	if _, err := tx.Exec(`INSERT INTO problem.banks(parent_id,id,data)VALUES('',$1,$2)`, bank.String(), bankData); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`CREATE TEMP TABLE model_scale AS SELECT n,gen_random_uuid() id,gen_random_uuid() acl,gen_random_uuid() content,gen_random_uuid() revision FROM generate_series(1,6000)n`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO problem.problems(id,slug,owner_id,bank_id,created_at,updated_at)SELECT id,$1||'-'||lpad(n::text,5,'0'),$2,$3,now(),now()FROM model_scale`, prefix, owner.ID, bank.String()); err != nil {
		t.Fatal(err)
	}
	branches := []LocalizedContent{{Branch: "Default", Title: "Scale problem", Statement: "Historical statement body"}}
	document, _ := json.Marshal(contentDocument{TypeCode: "traditional", TypeConfig: map[string]any{}, TimeLimitMS: 1000, MemoryLimitKB: 262144, Branches: branches, Metadata: &revisionMetadata{Meta: problemMeta{TagNames: []string{}}, Languages: DefaultProblemLanguages()}})
	summary := summaryJSON(Revision{TypeCode: "traditional", TypeConfig: map[string]any{}, TimeLimitMS: 1000, MemoryLimitKB: 262144, Branches: branches, metadata: &revisionMetadata{Meta: problemMeta{TagNames: []string{}}, Languages: DefaultProblemLanguages()}})
	if _, err := tx.Exec(`INSERT INTO problem.content_versions(id,problem_id,data,summary)SELECT content,id,$1,$2 FROM model_scale`, document, summary); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO problem.revisions(id,problem_id,revision_no,content_id,action,operation_id,state,created_by,reason,created_at,published_at)SELECT CASE WHEN v=3 THEN revision ELSE gen_random_uuid()END,id,v,content,'publish',gen_random_uuid(),'active',$1,'scale history',now(),now()FROM model_scale CROSS JOIN generate_series(1,3)v`, owner.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO problem.acl_revisions(id,problem_id,revision_no,created_by,reason,created_at)SELECT acl,id,1,$1,'scale audience',now()FROM model_scale`, owner.ID); err != nil {
		t.Fatal(err)
	}
	// 120,000 ACL entries, including irrelevant teams and exact role filters.
	if _, err := tx.Exec(`CREATE TEMP TABLE model_groups AS SELECT n,gen_random_uuid()::text id FROM generate_series(1,20)n; INSERT INTO team.teams(parent_id,id,data)SELECT '',id,jsonb_build_object('id',id,'name','Scale group')FROM model_groups; INSERT INTO team.members(parent_id,id,data)SELECT g.id,gen_random_uuid()::text,'"member"'::jsonb FROM model_groups g CROSS JOIN generate_series(1,500);`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO problem.acl_entries(revision_id,id,user_id,team_id,sitewide,team_roles,permission,effect,created_by,created_at)SELECT s.acl,gen_random_uuid(),NULL,CASE WHEN g.n=1 THEN NULL ELSE g.id END,g.n=1,CASE WHEN g.n=1 THEN '{}'::text[] ELSE ARRAY['member']::text[] END,'view','allow',$1,now()FROM model_scale s CROSS JOIN model_groups g`, owner.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE problem.problems p SET current_revision_id=s.revision,published_revision_id=s.revision,acl_revision_id=s.acl FROM model_scale s WHERE p.id=s.id`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := database.DB.Exec(`ANALYZE problem.problems;ANALYZE problem.revisions;ANALYZE problem.content_versions;ANALYZE problem.acl_entries;ANALYZE team.members`); err != nil {
		t.Fatal(err)
	}
	filter := ListFilter{BankID: bank, Scope: "public"}
	durations := []time.Duration{}
	for i := 0; i < 30; i++ {
		start := time.Now()
		items, total, err := service.ListProblemPage(reader.ID, filter, 1, 50)
		durations = append(durations, time.Since(start))
		if err != nil || total != 6000 || len(items) != 50 {
			t.Fatalf("page total=%d items=%d err=%v", total, len(items), err)
		}
		if items[0].CurrentRevision.Branches[0].Statement != "" {
			t.Fatal("directory loaded statement body")
		}
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	t.Logf("6000 problems, 18000 revisions, 120000 ACLs, 10000 memberships: first page P95=%s", durations[28])
	editorTimes := []time.Duration{}
	for i := 0; i < 30; i++ {
		start := time.Now()
		editor, err := service.Editor(owner.ID, prefix+"-00001")
		editorTimes = append(editorTimes, time.Since(start))
		if err != nil || editor.Version != 3 {
			t.Fatal("editor bootstrap", err)
		}
	}
	sort.Slice(editorTimes, func(i, j int) bool { return editorTimes[i] < editorTimes[j] })
	t.Logf("editor snapshot P95=%s", editorTimes[28])
	if os.Getenv("UNIFIED_MODEL_BENCH") == "1" && (durations[28] > 100*time.Millisecond || editorTimes[28] > 100*time.Millisecond) {
		t.Fatal("same-host P95 target exceeded")
	}
	query, args, err := service.directoryVisible(reader.ID, filter, "", false)
	if err != nil {
		t.Fatal(err)
	}
	var plan []byte
	if err := database.DB.QueryRow(`EXPLAIN(ANALYZE,BUFFERS,FORMAT JSON) `+query+` SELECT count(*) FROM visible`, args...).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	if path := os.Getenv("UNIFIED_MODEL_QUERY_PLAN"); path != "" {
		if err := os.WriteFile(path, plan, 0600); err != nil {
			t.Fatal(err)
		}
	}
}
