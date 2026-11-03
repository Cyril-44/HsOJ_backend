package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib"
	"hsoj/internal/storage"
)

func TestOfflineDriveTreeConversion(t *testing.T) {
	adminURL := os.Getenv("CI_POSTGRES_URL")
	if adminURL == "" {
		t.Skip("requires CI_POSTGRES_URL with isolated database creation privileges")
	}
	ctx := context.Background()
	admin, err := sql.Open("pgx", adminURL)
	if err != nil {
		t.Fatal("isolated PostgreSQL unavailable")
	}
	defer admin.Close()
	if err := admin.PingContext(ctx); err != nil {
		t.Fatal("isolated PostgreSQL unavailable")
	}

	t.Run("preflight apply replay and detect legacy rollback writes", func(t *testing.T) {
		dbURL := makeFixtureDB(t, ctx, admin, adminURL)
		good := seedGoodDrive(t, ctx, dbURL)
		t.Setenv("MAINTENANCE_DATABASE_URL", dbURL)
		if err := run(ctx, nil); err != nil {
			t.Fatal("preflight failed:", err)
		}
		db := openFixture(t, dbURL)
		assertDriveHead(t, db, good.driveID, 0, 0, 0)
		if err := run(ctx, []string{"--apply"}); err != nil {
			t.Fatal("apply failed:", err)
		}
		assertDriveHead(t, db, good.driveID, 1, 5, 5)
		var rawBefore int
		if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM storage.drive_nodes)+(SELECT count(*) FROM storage.node_history)+(SELECT count(*) FROM storage.file_versions)`).Scan(&rawBefore); err != nil {
			t.Fatal(err)
		}
		if rawBefore != 11 {
			t.Fatalf("legacy evidence changed or incomplete: %d rows", rawBefore)
		}
		var historicalFirst, historicalV2, historicalV3, deletedSnapshot int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM storage.drive_operation_entries e JOIN storage.drive_operations o ON o.id=e.operation_id WHERE o.drive_id=$1 AND o.revision_no=1 AND e.file_id=$2`, good.driveID, good.firstObject).Scan(&historicalFirst); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM storage.drive_operation_entries e JOIN storage.drive_operations o ON o.id=e.operation_id WHERE o.drive_id=$1 AND o.revision_no=2 AND e.file_id=$2`, good.driveID, good.secondVersion).Scan(&historicalV2); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM storage.drive_operation_entries e JOIN storage.drive_operations o ON o.id=e.operation_id WHERE o.drive_id=$1 AND o.revision_no=3 AND e.file_id=$2`, good.driveID, good.replacementObject).Scan(&historicalV3); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM storage.drive_operation_entries e JOIN storage.drive_operations o ON o.id=e.operation_id WHERE o.drive_id=$1 AND o.revision_no=5`, good.driveID).Scan(&deletedSnapshot); err != nil {
			t.Fatal(err)
		}
		if historicalFirst != 1 || historicalV2 != 1 || historicalV3 != 1 || deletedSnapshot != 0 {
			t.Fatalf("whole-drive history lost node versions or deletion state: first=%d v2=%d v3=%d deleted-head=%d", historicalFirst, historicalV2, historicalV3, deletedSnapshot)
		}
		var visible bool
		if err := db.QueryRowContext(ctx, `SELECT deleted_at IS NULL FROM storage.files WHERE id=$1`, good.firstObject).Scan(&visible); err != nil || !visible {
			t.Fatal("legacy deleted object was not made ordinarily readable", err)
		}
		var fileHistory int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM storage.file_history WHERE file_id=$1`, good.firstObject).Scan(&fileHistory); err != nil || fileHistory < 3 {
			t.Fatal("file visibility normalization did not append registry history", err)
		}
		service, err := storage.New("", "", "", "", false, db)
		if err != nil {
			t.Fatal("canonical storage service did not start after conversion:", err)
		}
		if record, err := service.AuthorizeDownload(good.ownerID, good.firstObject.String()); err != nil || record.ID != good.firstObject.String() || record.Deleted {
			t.Fatal("ordinary owner download authorization rejected restored legacy object", err)
		}
		if _, err := service.Get(ctx, good.firstObject.String()); err != nil {
			t.Fatal("ordinary object read rejected restored legacy object", err)
		}
		var baselineOperation uuid.UUID
		if err := db.QueryRowContext(ctx, `SELECT id FROM storage.drive_operations WHERE drive_id=$1 AND revision_no=1`, good.driveID).Scan(&baselineOperation); err != nil {
			t.Fatal(err)
		}
		restored, err := service.RestoreDriveEntries(ctx, good.ownerID, "fixture", 5, uuid.New(), baselineOperation, "after", []string{good.nodeID.String()}, "", false, "restore converted legacy file")
		if err != nil || restored.Revision != 6 {
			t.Fatal("historical deleted file could not be restored into the current drive", err)
		}
		if record, err := service.AuthorizeDownload(good.ownerID, good.firstObject.String()); err != nil || record.ID != good.firstObject.String() {
			t.Fatal("ordinary download authorization failed after history restore", err)
		}
		if _, err := service.Get(ctx, good.firstObject.String()); err != nil {
			t.Fatal("ordinary read failed after history restore", err)
		}
		if err := run(ctx, nil); err != nil {
			t.Fatal("unchanged second preflight did not validate/no-op:", err)
		}
		assertDriveHead(t, db, good.driveID, 1, 6, 6)

		// A rolled-back old API can still append to the retained legacy tables.
		// The converter must detect that data beyond its verified prefix.
		lateNode := uuid.New()
		if _, err := db.ExecContext(ctx, `INSERT INTO storage.files(id,category,owner_id,object_key,content_type,size_bytes,created_by) VALUES($1,'userdata',$2,$3,'text/plain',1,$2)`, lateNode, good.ownerID, lateNode.String()); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO storage.drive_nodes(id,drive_id,file_id,name) VALUES($1,$2,$1,'late.txt')`, lateNode, good.driveID); err != nil {
			t.Fatal(err)
		}
		if err := run(ctx, nil); err == nil {
			t.Fatal("repeat preflight silently ignored a new legacy node")
		}
		assertDriveHead(t, db, good.driveID, 1, 6, 6)
	})

	t.Run("foreign object blocks all writes", func(t *testing.T) {
		dbURL := makeFixtureDB(t, ctx, admin, adminURL)
		owner, foreign, driveID := uuid.New(), uuid.New(), uuid.New()
		seedUsersAndDrive(t, ctx, dbURL, owner, driveID)
		node := uuid.New()
		db := openFixture(t, dbURL)
		if _, err := db.ExecContext(ctx, `INSERT INTO auth.users(id,email,password_hash) VALUES($1,$2,'hash')`, foreign, foreign.String()+"@fixture.test"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO storage.files(id,category,owner_id,object_key,content_type,size_bytes) VALUES($1,'userdata',$2,$3,'text/plain',2)`, node, foreign, node.String()); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO storage.drive_nodes(id,drive_id,file_id,name) VALUES($1,$2,$1,'foreign.txt')`, node, driveID); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MAINTENANCE_DATABASE_URL", dbURL)
		if err := run(ctx, []string{"--apply"}); err == nil {
			t.Fatal("foreign-owned object was accepted")
		}
		assertDriveHead(t, db, driveID, 0, 0, 0)
	})
}

type seededDrive struct {
	ownerID, driveID, nodeID, firstObject, secondVersion, replacementObject uuid.UUID
}

func seedGoodDrive(t *testing.T, ctx context.Context, dbURL string) seededDrive {
	t.Helper()
	owner, driveID := uuid.New(), uuid.New()
	seedUsersAndDrive(t, ctx, dbURL, owner, driveID)
	db := openFixture(t, dbURL)
	node1, node2 := uuid.New(), uuid.New()
	secondVersion, replacement := uuid.New(), uuid.New()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []uuid.UUID{node1, node2, secondVersion, replacement} {
		size := 4
		if id == replacement {
			size = 5
		} else if id == secondVersion {
			size = 4
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO storage.files(id,category,owner_id,object_key,content_type,size_bytes,checksum_sha256,created_by) VALUES($1,'userdata',$2,$3,'text/plain',$4,$5,$2)`, id, owner, id.String(), size, id.String()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE storage.files SET deleted_at=now() WHERE id=$1`, node1); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO storage.drive_nodes(id,drive_id,file_id,name) VALUES($1,$2,$1,'nested/input.txt'),($3,$2,$3,'output.txt')`, node1, driveID, node2); err != nil {
		t.Fatal(err)
	}
	var initial time.Time
	if err := tx.QueryRowContext(ctx, `SELECT min(occurred_at) FROM storage.node_history WHERE node_id IN ($1,$2)`, node1, node2).Scan(&initial); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		node, object uuid.UUID
		size         int
	}{{node1, node1, 4}, {node2, node2, 4}} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO storage.file_versions(file_id,registry_file_id,version_no,object_key,checksum,size_bytes,created_by,created_at) VALUES($1,$2,1,$3,$4,$5,$6,$7)`, row.node, row.object, row.object.String(), row.object.String(), row.size, owner, initial); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `SELECT pg_sleep(0.02)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO storage.file_versions(file_id,registry_file_id,version_no,object_key,checksum,size_bytes,created_by) VALUES($1,$2,2,$3,$4,4,$5)`, node1, secondVersion, secondVersion.String(), secondVersion.String(), owner); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `SELECT pg_sleep(0.02)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO storage.file_versions(file_id,registry_file_id,version_no,object_key,checksum,size_bytes,created_by) VALUES($1,$2,3,$3,$4,5,$5)`, node1, replacement, replacement.String(), replacement.String(), owner); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `SELECT pg_sleep(0.02)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE storage.drive_nodes SET file_id=$2,name='nested/renamed.txt',updated_at=clock_timestamp() WHERE id=$1`, node1, replacement); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `SELECT pg_sleep(0.02)`); err != nil {
		t.Fatal(err)
	}
	deleteTx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deleteTx.ExecContext(ctx, `UPDATE storage.drive_nodes SET deleted_at=now(),updated_at=now() WHERE id IN ($1,$2)`, node1, node2); err != nil {
		t.Fatal(err)
	}
	if err := deleteTx.Commit(); err != nil {
		t.Fatal(err)
	}
	return seededDrive{owner, driveID, node1, node1, secondVersion, replacement}
}

func seedUsersAndDrive(t *testing.T, ctx context.Context, dbURL string, owner, driveID uuid.UUID) {
	t.Helper()
	db := openFixture(t, dbURL)
	if _, err := db.ExecContext(ctx, `INSERT INTO auth.users(id,email,password_hash) VALUES($1,$2,'hash')`, owner, owner.String()+"@fixture.test"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO storage.drives(id,name,bucket,owner_id,created_at) VALUES($1,'fixture','hsoj-files',$2,now()-interval '1 day')`, driveID, owner); err != nil {
		t.Fatal(err)
	}
}

func makeFixtureDB(t *testing.T, ctx context.Context, admin *sql.DB, adminURL string) string {
	t.Helper()
	name := "hsoj_drive_tree_" + uuid.NewString()[:8]
	if _, err := admin.ExecContext(ctx, `CREATE DATABASE `+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), `DROP DATABASE `+pgx.Identifier{name}.Sanitize()+` WITH (FORCE)`)
	})
	parsed, err := url.Parse(adminURL)
	if err != nil {
		t.Fatal(err)
	}
	parsed.Path = "/" + name
	dbURL := parsed.String()
	fixture := openFixture(t, dbURL)
	legacyDDL, err := os.ReadFile(filepath.Join("..", "rebuild-problem-model", "testdata", "source-schema.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.ExecContext(ctx, string(legacyDDL)); err != nil {
		t.Fatal("apply isolated legacy schema:", err)
	}
	fileManagerDDL, err := os.ReadFile(filepath.Join("..", "..", "db", "migrations", "file-manager.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.ExecContext(ctx, string(fileManagerDDL)); err != nil {
		t.Fatal("apply additive file-manager schema:", err)
	}
	return dbURL
}

func openFixture(t *testing.T, dbURL string) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgx", dbURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Ping(); err != nil {
		db.Close()
		t.Fatal("fixture database unavailable:", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func assertDriveHead(t *testing.T, db *sql.DB, driveID uuid.UUID, format int16, revision, operations int64) {
	t.Helper()
	var actualFormat int16
	var actualRevision, actualOperations int64
	if err := db.QueryRow(`SELECT tree_format_version,revision_no FROM storage.drives WHERE id=$1`, driveID).Scan(&actualFormat, &actualRevision); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM storage.drive_operations WHERE drive_id=$1`, driveID).Scan(&actualOperations); err != nil {
		t.Fatal(err)
	}
	if actualFormat != format || actualRevision != revision || actualOperations != operations {
		t.Fatalf("drive head = format %d, revision %d, %d operations; want %d, %d, %d", actualFormat, actualRevision, actualOperations, format, revision, operations)
	}
}

func TestReportEncodesBatchPrecisionNote(t *testing.T) {
	value := report{TimestampPrecision: timestampPrecisionNote, Drives: []driveResult{}}
	raw, err := json.Marshal(value)
	if err != nil || !strings.Contains(string(raw), "exact cross-file batch boundaries") {
		t.Fatal("batch precision limitation is absent from report")
	}
}
