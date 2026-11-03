package main

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"hsoj/internal/auth"
	"hsoj/internal/problem"
)

func TestConversionPreservesOriginalReferencesAndSeparatesDraft(t *testing.T) {
	owner, pid, bank := uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC()
	var p legacyProblem
	p.Problem.ID, p.Problem.OwnerID, p.Problem.BankID, p.Problem.Slug = pid, owner, bank, "fixture"
	p.Problem.CreatedAt, p.Problem.UpdatedAt = now.Add(-time.Hour), now
	r := legacyRevision{Revision: problem.Revision{ID: uuid.New(), ProblemID: pid, RevisionNo: 1, TypeCode: "traditional", TypeConfig: map[string]any{}, TimeLimitMS: 1000, MemoryLimitKB: 262144, Branches: []problem.LocalizedContent{{Branch: "Default", Title: "Published"}}, CreatedBy: owner, CreatedAt: now.Add(-time.Hour), PublishedAt: &now, State: problem.StateActive}, Visibility: "public"}
	p.Problem.CurrentRevisionID = r.ID
	data := problem.TestDataRevision{ID: uuid.New(), ProblemID: pid, ProblemRevisionID: r.ID, CreatedBy: owner, CreatedAt: now.Add(-time.Minute), PublishedAt: &now, Groups: []problem.Group{{ID: uuid.New(), Name: "Sub3", Score: 10, Cases: []problem.Case{{ID: uuid.New(), Type: "traditional", Input: problem.Asset{Text: "1"}, ExpectedOutput: problem.Asset{Text: "2"}}}}}}
	model := &legacyModel{Users: map[uuid.UUID]legacyAccount{owner: {ID: owner}}, Domains: map[uuid.UUID]bool{uuid.Nil: true}}
	converted, err := buildProblem(p, problemSource{Revisions: []legacyRevision{r}, Testdata: []problem.TestDataRevision{data}}, model, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if converted.Revisions[0].ID != r.ID || converted.Components[data.ID].Judged.ProblemRevisionID != r.ID {
		t.Fatal("original references rewritten")
	}
	var published convertedRevision
	for _, v := range converted.Revisions {
		if v.ID == converted.Published {
			published = v
		}
	}
	judged := converted.Components[published.Data].Judged
	if judged == nil || judged.ProblemRevisionID != published.ID || judged.Groups[0].Score != 10 {
		t.Fatal("published whole-problem baseline lost scoring or pin")
	}
	if len(converted.Grants) != 1 || converted.Grants[0].SubjectID != uuid.Nil {
		t.Fatal("public root audience missing")
	}
	r.Visibility = "unlisted"
	hidden, err := buildProblem(p, problemSource{Revisions: []legacyRevision{r}}, model, now)
	if err != nil || len(hidden.Grants) != 0 {
		t.Fatal("unlisted gained sitewide access")
	}
}

func TestOfflineRebuildUsesEmptyIsolatedDestination(t *testing.T) {
	adminURL := os.Getenv("CI_POSTGRES_URL")
	if adminURL == "" {
		t.Skip("requires isolated database creation privileges")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatal("isolated PostgreSQL unavailable")
	}
	defer admin.Close(ctx)
	makeDB := func() string {
		t.Helper()
		name := "hsoj_conversion_" + uuid.New().String()[:8]
		if _, err := admin.Exec(ctx, `CREATE DATABASE `+pgx.Identifier{name}.Sanitize()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = admin.Exec(ctx, `DROP DATABASE `+pgx.Identifier{name}.Sanitize()+` WITH (FORCE)`) })
		cfg, err := url.Parse(adminURL)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Path = "/" + name
		return cfg.String()
	}
	sourceURL, targetURL := makeDB(), makeDB()
	source, err := pgx.Connect(ctx, sourceURL)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close(ctx)
	ddl, err := os.ReadFile("testdata/source-schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.Exec(ctx, string(ddl)); err != nil {
		t.Fatal(err)
	}
	owner, pid, bank := uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC()
	missingFile := uuid.New()
	if _, err := source.Exec(ctx, `INSERT INTO auth.users(id,email,display_name,password_hash,role,profile) VALUES($1,'migration@example.test','Owner','retained-password-hash','admin',$2)`, owner, jsonBytes(map[string]any{"userId": owner, "displayName": "Owner", "profileVisibility": "private", "personalDomainId": owner})); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Exec(ctx, `INSERT INTO domain.domains(parent_id,id,data) VALUES('',$1,$2)`, uuid.Nil.String(), jsonBytes(map[string]any{"id": uuid.Nil, "kind": "global", "name": "Root"})); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Exec(ctx, `INSERT INTO domain.participants(parent_id,id,data) VALUES($1,$2,'"manager"'::jsonb)`, uuid.NewString(), owner.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Exec(ctx, `INSERT INTO problem.banks(parent_id,id,data) VALUES('',$1,$2)`, bank.String(), jsonBytes(map[string]any{"id": bank, "slug": "main", "displayName": "Main", "kind": "local", "isPrimary": true})); err != nil {
		t.Fatal(err)
	}
	originalProfile := auth.PublicProfile{UserID: owner, DisplayName: "Owner", Bio: "Existing biography", UpdatedAt: now}
	if _, err := source.Exec(ctx, `UPDATE auth.users SET profile=$2 WHERE id=$1`, owner, jsonBytes(map[string]any{"userId": owner, "displayName": "Owner", "bio": originalProfile.Bio, "updatedAt": now, "profileVisibility": "private", "personalDomainId": owner})); err != nil {
		t.Fatal(err)
	}
	originalProfileRevision := auth.ProfileRevision{ID: uuid.New(), RevisionNo: 1, Profile: originalProfile, ChangedBy: owner, CreatedAt: now}
	if _, err := source.Exec(ctx, `INSERT INTO auth.profile_revisions(id,user_id,revision_no,data) VALUES($1,$2,1,$3)`, originalProfileRevision.ID, owner, jsonBytes(originalProfileRevision)); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Exec(ctx, `INSERT INTO domain.personal_profiles(parent_id,id,data) VALUES('',$1,$2)`, owner.String(), jsonBytes(map[string]any{"description": "Personal introduction", "iconUrl": "https://example.test/avatar.png"})); err != nil {
		t.Fatal(err)
	}
	var p legacyProblem
	p.Problem.ID, p.Problem.OwnerID, p.Problem.BankID, p.Problem.Slug = pid, owner, bank, "migrate-task"
	p.Problem.CreatedAt, p.Problem.UpdatedAt = now, now
	r := legacyRevision{Revision: problem.Revision{ID: uuid.New(), ProblemID: pid, RevisionNo: 1, TypeCode: "traditional", TypeConfig: map[string]any{"checker": map[string]any{"fileId": missingFile.String()}}, Branches: []problem.LocalizedContent{{Branch: "Default", Title: "Original"}}, TimeLimitMS: 1000, MemoryLimitKB: 262144, CreatedBy: owner, CreatedAt: now, PublishedAt: &now, State: problem.StateActive}, Visibility: "public"}
	p.Problem.CurrentRevisionID = r.ID
	for _, row := range []struct {
		table, parent, id string
		value             any
	}{{"problem.problems", "", pid.String(), p}, {"problem.revisions", pid.String(), r.ID.String(), r}} {
		if _, err := source.Exec(ctx, `INSERT INTO `+qualified(row.table).Sanitize()+`(parent_id,id,data)VALUES($1,$2,$3)`, row.parent, row.id, jsonBytes(row.value)); err != nil {
			t.Fatal(err)
		}
	}
	otherBank, otherID, otherRevision, unavailable := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if _, err := source.Exec(ctx, `INSERT INTO problem.banks(parent_id,id,data) VALUES('',$1,$2)`, otherBank.String(), jsonBytes(map[string]any{"id": otherBank, "slug": "synced", "displayName": "Synced"})); err != nil {
		t.Fatal(err)
	}
	var outside legacyProblem
	outside.Problem.ID, outside.Problem.OwnerID, outside.Problem.BankID, outside.Problem.Slug = otherID, owner, otherBank, "sync-excluded"
	outside.Problem.CurrentRevisionID = otherRevision
	outside.Problem.CreatedAt, outside.Problem.UpdatedAt = now, now
	outsideVersion := legacyRevision{Revision: problem.Revision{ID: otherRevision, ProblemID: otherID, RevisionNo: 1, CreatedBy: owner, CreatedAt: now, Branches: []problem.LocalizedContent{{Branch: "Default", Title: "Synced"}}, TypeConfig: map[string]any{"checker": map[string]any{"fileId": unavailable}}}}
	for _, row := range []struct {
		table, parent, id string
		value             any
	}{{"problem.problems", "", otherID.String(), outside}, {"problem.revisions", otherID.String(), otherRevision.String(), outsideVersion}} {
		if _, err := source.Exec(ctx, `INSERT INTO `+qualified(row.table).Sanitize()+`(parent_id,id,data)VALUES($1,$2,$3)`, row.parent, row.id, jsonBytes(row.value)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("SOURCE_DATABASE_URL", sourceURL)
	t.Setenv("TARGET_DATABASE_URL", targetURL)
	directory := t.TempDir()
	schema := filepath.Join("..", "..", "db", "schema.sql")
	blockedReport := filepath.Join(directory, "blocked.json")
	if err := run(ctx, []string{"--bank", "main", "--apply", "--schema", schema, "--report", blockedReport}); err == nil {
		t.Fatal("conversion accepted a missing historical file reference")
	}
	var blocked report
	blockedRaw, err := os.ReadFile(blockedReport)
	if err != nil || json.Unmarshal(blockedRaw, &blocked) != nil || blocked.Applied || len(blocked.MissingObjects) != 1 || blocked.MissingObjects[0].ID != missingFile || blocked.MissingObjects[0].Problems[0] != "migrate-task" {
		t.Fatal("missing reference diagnostics lost")
	}
	if _, err := source.Exec(ctx, `INSERT INTO storage.files(id,category,owner_id,object_key) VALUES($1,'assets',$2,$3)`, missingFile, owner, missingFile.String()); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, []string{"--schema", schema, "--report", filepath.Join(directory, "all-blocked.json")}); err == nil {
		t.Fatal("full conversion ignored a missing unselected-bank file")
	}
	dependencyTx, err := source.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dependencyTx.Exec(ctx, `INSERT INTO judge.submissions(parent_id,id,data)VALUES('',$1,$2)`, uuid.NewString(), jsonBytes(map[string]any{"submission": map[string]any{"problemSlug": "sync-excluded"}})); err != nil {
		t.Fatal(err)
	}
	if err := validateSelectedDependencies(ctx, dependencyTx, &legacyModel{Problems: []legacyProblem{p}}); err == nil {
		t.Fatal("bank selection accepted dangling submission references")
	}
	if err := dependencyTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, []string{"--bank", "main", "--schema", schema, "--report", filepath.Join(directory, "check.json")}); err != nil {
		t.Fatal(err)
	}
	target, err := pgx.Connect(ctx, targetURL)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close(ctx)
	var count int
	if err := target.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_schema='problem'`).Scan(&count); err != nil || count != 0 {
		t.Fatal("preflight wrote destination")
	}
	if err := run(ctx, []string{"--bank", "main", "--apply", "--schema", schema, "--report", filepath.Join(directory, "applied.json")}); err != nil {
		t.Fatal(err)
	}
	var hash string
	var profile map[string]any
	if err := target.QueryRow(ctx, `SELECT password_hash,profile FROM auth.users WHERE id=$1`, owner).Scan(&hash, &profile); err != nil {
		t.Fatal(err)
	}
	if hash != "retained-password-hash" || profile["profileVisibility"] != nil || profile["personalDomainId"] != nil {
		t.Fatal("account conversion invalid")
	}
	var participantRole string
	if err := target.QueryRow(ctx, `SELECT data#>>'{}' FROM domain.participants WHERE id=$1`, owner.String()).Scan(&participantRole); err != nil || participantRole != "manager" {
		t.Fatal("scalar JSON participant role changed during COPY", err)
	}
	if profile["bio"] != "Existing biography\n\nPersonal introduction" || profile["avatarUrl"] != "https://example.test/avatar.png" {
		t.Fatal("personal profile was lost")
	}
	var retained, merged auth.ProfileRevision
	if err := target.QueryRow(ctx, `SELECT data FROM auth.profile_revisions WHERE id=$1`, originalProfileRevision.ID).Scan(&retained); err != nil {
		t.Fatal(err)
	}
	if err := target.QueryRow(ctx, `SELECT data FROM auth.profile_revisions WHERE user_id=$1 ORDER BY revision_no DESC LIMIT 1`, owner).Scan(&merged); err != nil {
		t.Fatal(err)
	}
	if retained.Profile.Bio != originalProfile.Bio || merged.RevisionNo != 2 || merged.Profile.Bio != profile["bio"] {
		t.Fatal("profile merge overwrote history or has no revision")
	}
	if err := target.QueryRow(ctx, `SELECT count(*) FROM problem.problems WHERE id=$1 AND owner_id=$2 AND published_revision_id IS NOT NULL`, pid, owner).Scan(&count); err != nil || count != 1 {
		t.Fatal("problem missing")
	}
	if err := target.QueryRow(ctx, `SELECT count(*) FROM problem.problems`).Scan(&count); err != nil || count != 1 {
		t.Fatal("unselected bank was migrated", err)
	}
	if err := source.QueryRow(ctx, `SELECT count(*) FROM problem.problems`).Scan(&count); err != nil || count != 2 {
		t.Fatal("bank selection changed the original database", err)
	}
	if err := run(ctx, []string{"--apply", "--schema", schema, "--report", filepath.Join(directory, "repeated.json")}); err == nil {
		t.Fatal("repeated apply accepted")
	}
	var reportData report
	raw, err := os.ReadFile(filepath.Join(directory, "applied.json"))
	if err != nil || json.Unmarshal(raw, &reportData) != nil || !reportData.Applied || reportData.Bank != "main" || reportData.SkippedProblems != 1 {
		t.Fatal("missing conversion receipt")
	}
}

func TestOfflineRebuildBlocksLegacyPersonalDriveRows(t *testing.T) {
	adminURL := os.Getenv("CI_POSTGRES_URL")
	if adminURL == "" {
		t.Skip("requires CI_POSTGRES_URL with isolated database creation privileges")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatal("isolated PostgreSQL unavailable")
	}
	defer admin.Close(ctx)
	makeDB := func() string {
		t.Helper()
		name := "hsoj_drive_rebuild_" + uuid.NewString()[:8]
		if _, err := admin.Exec(ctx, `CREATE DATABASE `+pgx.Identifier{name}.Sanitize()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = admin.Exec(context.Background(), `DROP DATABASE `+pgx.Identifier{name}.Sanitize()+` WITH (FORCE)`)
		})
		cfg, err := url.Parse(adminURL)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Path = "/" + name
		return cfg.String()
	}
	sourceURL, targetURL := makeDB(), makeDB()
	source, err := pgx.Connect(ctx, sourceURL)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close(ctx)
	legacyDDL, err := os.ReadFile(filepath.Join("testdata", "source-schema.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.Exec(ctx, string(legacyDDL)); err != nil {
		t.Fatal(err)
	}
	owner, driveID, fileID := uuid.New(), uuid.New(), uuid.New()
	if _, err := source.Exec(ctx, `INSERT INTO auth.users(id,email,password_hash) VALUES($1,$2,'hash')`, owner, owner.String()+"@fixture.test"); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Exec(ctx, `INSERT INTO storage.drives(id,name,bucket,owner_id) VALUES($1,'drive','hsoj-files',$2)`, driveID, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Exec(ctx, `INSERT INTO storage.files(id,category,owner_id,object_key) VALUES($1,'userdata',$2,$3)`, fileID, owner, fileID.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Exec(ctx, `INSERT INTO storage.drive_nodes(id,drive_id,file_id,name) VALUES($1,$2,$1,'legacy.txt')`, fileID, driveID); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SOURCE_DATABASE_URL", sourceURL)
	t.Setenv("TARGET_DATABASE_URL", targetURL)
	reportPath := filepath.Join(t.TempDir(), "report.json")
	if err := run(ctx, []string{"--report", reportPath}); err == nil || !strings.Contains(err.Error(), "migrate-drive-tree") {
		t.Fatalf("legacy drive data was not blocked with guidance: %v", err)
	}
	var tables int
	target, err := pgx.Connect(ctx, targetURL)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close(ctx)
	if err := target.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_schema NOT IN ('pg_catalog','information_schema') AND table_type='BASE TABLE'`).Scan(&tables); err != nil || tables != 0 {
		t.Fatal("blocked rebuild wrote target schema", err)
	}
}
