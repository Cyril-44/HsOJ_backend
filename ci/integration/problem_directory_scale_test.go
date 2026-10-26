package integration

import (
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"hsoj/internal/auth"
	"hsoj/internal/domain"
	"hsoj/internal/problem"
	"hsoj/internal/store"
	"os"
	"testing"
	"time"
)

func TestSQLProblemReadPathsAtCatalogScale(t *testing.T) {
	if os.Getenv("LIVE_DATABASE_URL") == "" {
		t.Skip("run with ci/postgres.sh")
	}
	db, err := store.Open(os.Getenv("LIVE_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.DB.Close()
	accounts := auth.New("a", "r", time.Minute, time.Hour)
	if err := accounts.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	owner, _, err := accounts.Register(uuid.NewString()+"@example.com", "password1234", "catalog owner")
	if err != nil {
		t.Fatal(err)
	}
	if err := accounts.SetRole(owner.ID, "user"); err != nil {
		t.Fatal(err)
	}
	domains := domain.NewService(accounts)
	if err := domains.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	service := problem.NewService(sqlProblemIdentities{accounts, domains})
	service.SetDomainPermissions(domains)
	if err := service.UseDatabase(db.DB); err != nil {
		t.Fatal(err)
	}
	prefix := "scale-" + uuid.NewString()
	main, other := uuid.New(), uuid.New()
	for _, bank := range []uuid.UUID{main, other} {
		raw, _ := json.Marshal(problem.Bank{ID: bank, Slug: bank.String(), IsEnabled: true})
		if _, err := db.DB.Exec(`INSERT INTO problem.banks(parent_id,id,data) VALUES('',$1,$2)`, bank.String(), raw); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		for _, table := range []string{"problem.revisions", "problem.drafts", "problem.testdata"} {
			if _, err := db.DB.Exec(`UPDATE `+table+` SET deleted_at=now() WHERE parent_id IN (SELECT id FROM problem.problems WHERE data->'problem'->>'slug' LIKE $1)`, prefix+"%"); err != nil {
				t.Error(err)
			}
		}
		if _, err := db.DB.Exec(`UPDATE problem.problems SET deleted_at=now() WHERE data->'problem'->>'slug' LIKE $1`, prefix+"%"); err != nil {
			t.Error(err)
		}
	}()
	_, err = db.DB.Exec(`INSERT INTO problem.problems(parent_id,id,data)
 SELECT '',md5($1||n::text)::uuid::text,jsonb_build_object('problem',jsonb_build_object(
 'id',md5($1||n::text)::uuid,'slug',$1||'-'||lpad(n::text,5,'0'),'bankId',CASE WHEN n<=6 THEN $2 ELSE $3 END,
 'ownerId',$4::text,'domainId','00000000-0000-0000-0000-000000000000','currentRevisionId',md5($1||n::text||':3')::uuid,
 'createdAt',now(),'updatedAt',now(),'languages',jsonb_build_array(jsonb_build_object('language','cpp','version','17'))),
 'meta',jsonb_build_object('tagNames',jsonb_build_array('DraftTag'),'difficulty',7)) FROM generate_series(1,6000)n`, prefix, main.String(), other.String(), owner.ID.String())
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.DB.Exec(`INSERT INTO problem.revisions(parent_id,id,data)
 SELECT md5($1||n::text)::uuid::text,md5($1||n::text||':'||v::text)::uuid::text,jsonb_build_object(
 'id',md5($1||n::text||':'||v::text)::uuid,'problemId',md5($1||n::text)::uuid,'revisionNo',v,'state',CASE WHEN v=3 THEN 'draft' ELSE 'active' END,
 'publishedAt',CASE WHEN v=3 THEN NULL ELSE now() END,'visibility','public','typeCode','traditional','typeConfig','{}'::jsonb,
 'timeLimitMs',1000,'memoryLimitKb',262144,'createdAt',now(),'createdBy',$2::text,
 'branches',jsonb_build_array(jsonb_build_object('branch','Default','title',CASE WHEN v=3 THEN 'Draft title' ELSE 'Published title' END,'statement',repeat('body ',400))),
 'metadata',jsonb_build_object('meta',jsonb_build_object('tagNames',jsonb_build_array('PublishedTag'),'difficulty',2),'languages','[]'::jsonb))
 FROM generate_series(1,6000)n CROSS JOIN generate_series(1,3)v`, prefix, owner.ID.String())
	if err != nil {
		t.Fatal(err)
	}
	// A typed decoder would reject these unrelated rows. Read paths must not touch them.
	for _, table := range []string{"problem.drafts", "problem.testdata"} {
		if _, err := db.DB.Exec(`INSERT INTO `+table+`(parent_id,id,data) VALUES($1,$2,'"unrelated invalid fixture"'::jsonb)`, uuid.NewString(), uuid.NewString()); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		for _, table := range []string{"problem.drafts", "problem.testdata"} {
			db.DB.Exec(`UPDATE ` + table + ` SET deleted_at=now() WHERE data='"unrelated invalid fixture"'::jsonb`)
		}
	}()
	if got := service.Types(); len(got) != 4 {
		t.Fatalf("catalog query returned %d types", len(got))
	}
	for _, test := range []struct {
		bank                     uuid.UUID
		page, size, total, count int
	}{{main, 1, 50, 6, 6}, {other, 1, 50, 5994, 50}, {other, 2, 50, 5994, 50}, {main, 10, 50, 6, 0}} {
		items, total, err := service.ListProblemPage(owner.ID, problem.ListFilter{BankID: test.bank}, test.page, test.size)
		if err != nil || total != test.total || len(items) != test.count {
			t.Fatalf("page=%+v total=%d count=%d error=%v", test, total, len(items), err)
		}
		for _, item := range items {
			if item.BankID != test.bank || item.CurrentRevision.Branches[0].Statement != "" || item.CurrentRevision.Branches[0].Title != "Draft title" {
				t.Fatalf("page projection incorrect: %+v", item)
			}
		}
	}
	snapshot, err := service.Editor(owner.ID, prefix+"-00001")
	if err != nil || snapshot.CurrentRevision.RevisionNo != 3 || snapshot.CurrentRevision.Branches[0].Statement == "" {
		t.Fatal("editor did not load current content", err)
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	json.Unmarshal(raw, &fields)
	for _, key := range []string{"revisions", "grants", "stats", "myStatus"} {
		if _, ok := fields[key]; ok {
			t.Fatal("editor loaded unnecessary field", key)
		}
	}
	// Tight CPU assertions are left to deployment benchmarks; CI checks exact data and bounded materialization.
	start := time.Now()
	for i := 0; i < 30; i++ {
		if _, _, err := service.ListProblemPage(owner.ID, problem.ListFilter{BankID: main}, 1, 50); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("6000 problems / 18000 revisions, first bank page: mean %s", time.Since(start)/30)
	history, err := service.ReaderRevisions(owner.ID, prefix+"-00001")
	if err != nil || len(history) != 3 {
		t.Fatal("on-demand history lost", err)
	}
	// Denied and published-only readers must not gain editor access.
	reader, _, err := accounts.Register(uuid.NewString()+"@example.com", "password1234", "reader")
	if err != nil {
		t.Fatal(err)
	}
	accounts.SetRole(reader.ID, "user")
	if _, err := service.Editor(reader.ID, snapshot.Slug); err != problem.ErrNotFound {
		t.Fatal("non-editor accessed snapshot", err)
	}
	items, total, err := service.ListProblemPage(reader.ID, problem.ListFilter{BankID: main, Q: "Published", Tags: []string{"PublishedTag"}, Difficulty: 2}, 1, 3)
	if err != nil || total != 6 || len(items) != 3 || items[0].CurrentRevision.RevisionNo != 2 {
		t.Fatal("published filter/page changed", total, err)
	}
	if got, _, err := service.ListProblemPage(reader.ID, problem.ListFilter{BankID: main, Q: "Draft title"}, 1, 50); err != nil || len(got) != 0 {
		t.Fatal("draft title leaked", err)
	}
	// A malformed field in a different bank cannot affect this bank or the editor.
	_, err = db.DB.Exec(`UPDATE problem.revisions SET data=jsonb_set(data,'{timeLimitMs}','"not an integer"') WHERE parent_id=md5($1||'6000')::uuid::text`, prefix)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.ListProblemPage(owner.ID, problem.ListFilter{BankID: main}, 1, 50); err != nil {
		t.Fatal("decoded an unrelated bank", err)
	}
	if _, err := service.Editor(owner.ID, prefix+"-00001"); err != nil {
		t.Fatal(err)
	}
	if len(service.Types()) != 4 {
		t.Fatal(fmt.Sprint("catalog changed"))
	}
}
