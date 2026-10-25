package main

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/storage"
	"hsoj/internal/store"
)

func TestLiveOfflineFileHistoryConversion(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	admin, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.DB.Close() })
	name := "hsoj_history_" + uuid.New().String()[:8]
	if _, err = admin.DB.Exec(`CREATE DATABASE ` + name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("invalid isolated database URL")
	}
	u.Path = "/" + name
	db, err := store.Open(u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.DB.Close()
		if _, err := admin.DB.Exec(`DROP DATABASE ` + name + ` WITH (FORCE)`); err != nil {
			t.Error(err)
		}
	})
	raw, err := os.ReadFile("../../db/schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.DB.Exec(string(raw)); err != nil {
		t.Fatal(err)
	}
	if _, err = db.DB.Exec(`DROP TABLE storage.problem_file_entries,storage.problem_file_revisions;
DROP TRIGGER record_file_history ON storage.files;
CREATE TRIGGER record_file_history AFTER INSERT OR UPDATE ON storage.files FOR EACH ROW EXECUTE FUNCTION storage.record_file_history()`); err != nil {
		t.Fatal(err)
	}
	owner := uuid.New()
	slug := "legacy-files"
	if _, err = db.DB.Exec(`INSERT INTO auth.users(id,email,password_hash,role) VALUES($1,'legacy@example.com','fixture','admin')`, owner); err != nil {
		t.Fatal(err)
	}
	ids := []string{uuid.NewString(), uuid.NewString()}
	for i, id := range ids {
		if _, err = db.DB.Exec(`INSERT INTO storage.files(id,category,owner_id,created_by,problem_slug,path,object_key,size_bytes) VALUES($1::uuid,'problem_file',$2,$2,$3,$4,$1::text,1)`, id, owner, slug, []string{"1.in", "2.in"}[i]); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := db.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(`UPDATE storage.files SET deleted_at=now(),updated_at=now() WHERE id=ANY($1::uuid[])`, ids); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if _, err = tx.Exec(`INSERT INTO audit.events(id,source,action,actor_id,target_type,target_id,summary,reason) VALUES($1,'problem','file_delete_batch',$2,'problem',$3,'batch delete','legacy batch')`, uuid.New(), owner, slug); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := storage.New("", "", "", "", false, db.DB); err == nil {
		t.Fatal("old schema was silently accepted")
	}
	dir := t.TempDir()
	configFile := filepath.Join(dir, "config.yaml")
	if err = os.WriteFile(configFile, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", configFile)
	t.Setenv("DATABASE_URL", u.String())
	t.Setenv("RECAPTCHA_ENABLED", "false")
	schemaFile := filepath.Join(dir, "schema.sql")
	if err = os.WriteFile(schemaFile, raw, 0600); err != nil {
		t.Fatal(err)
	}
	dry := filepath.Join(dir, "dry.json")
	if err = run([]string{"-schema", schemaFile, "-backup", dry}); err != nil {
		t.Fatal(err)
	}
	var exists bool
	if err = db.DB.QueryRow(`SELECT to_regclass('storage.problem_file_revisions') IS NOT NULL`).Scan(&exists); err != nil || exists {
		t.Fatalf("dry run changed schema: %t %v", exists, err)
	}
	backup := filepath.Join(dir, "before.json")
	var appRole string
	if err = db.DB.QueryRow(`SELECT current_user`).Scan(&appRole); err != nil {
		t.Fatal(err)
	}
	if err = run([]string{"-apply", "-app-role", appRole, "-schema", schemaFile, "-backup", backup}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(backup)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("backup is not private")
	}
	var report report
	data, err := os.ReadFile(backup)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if !report.Applied || report.OperationCount != 2 || len(report.History) != 4 {
		t.Fatalf("conversion lost original history: %+v", report)
	}
	s, err := storage.New("", "", "", "", false, db.DB)
	if err != nil {
		t.Fatal(err)
	}
	history, err := s.ProblemFileHistory(context.Background(), slug, 0, 30)
	if err != nil || len(history.Items) != 2 || history.Items[0].Action != "delete" || history.Items[0].FileCount != 0 || history.Items[0].ChangeCount != 2 {
		t.Fatalf("legacy batch split or final state changed: %+v %v", history, err)
	}
	var count int
	if err = db.DB.QueryRow(`SELECT count(*) FROM storage.file_history`).Scan(&count); err != nil || count != 4 {
		t.Fatalf("original immutable audit changed: %d %v", count, err)
	}
	if err = s.RestoreProblemFiles(context.Background(), owner, slug, history.Items[1].ID, history.CurrentRevision, "restore imported snapshot", nil); err != nil {
		t.Fatal(err)
	}
	if len(s.ProblemFiles(slug)) != 2 {
		t.Fatal("imported whole snapshot cannot be restored")
	}
	if err = run([]string{"-apply", "-schema", schemaFile, "-backup", filepath.Join(dir, "repeat.json")}); err == nil {
		t.Fatal("conversion ran twice")
	}
}
