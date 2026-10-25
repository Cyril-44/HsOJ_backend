// restore-problems imports legacy problem backups into the current row model.
// It never executes the backup's SQL or restores accounts/configuration.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"hsoj/internal/platform/config"
	"hsoj/internal/problem"
	"hsoj/internal/store"
)

type dirsFlag []string

func (d *dirsFlag) String() string     { return strings.Join(*d, ",") }
func (d *dirsFlag) Set(s string) error { *d = append(*d, s); return nil }

type restoreReport struct {
	Applied  bool              `json:"applied"`
	ChangeID string            `json:"changeId,omitempty"`
	RunID    string            `json:"runId"`
	Backups  map[string]string `json:"backups"`
	Problems []restoredProblem `json:"problems"`
	Skipped  []string          `json:"skipped"`
	Rows     int               `json:"rows"`
}

func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, "restore failed:", e)
		os.Exit(1)
	}
}
func run() error {
	var dirs dirsFlag
	flag.Var(&dirs, "backup", "legacy backup directory (repeatable, disjoint problems only)")
	actorText := flag.String("actor", "", "current administrator UUID")
	apply := flag.Bool("apply", false, "commit the validated import; default is read-only")
	output := flag.String("report", "", "new private JSON report path (required)")
	rollback := flag.String("rollback", "", "restore an import using its operation UUID instead")
	flag.Parse()
	actor, e := uuid.Parse(*actorText)
	if e != nil || actor == uuid.Nil {
		return fmt.Errorf("a current administrator UUID is required")
	}
	if *output == "" {
		return fmt.Errorf("a report path is required")
	}
	out, e := os.OpenFile(*output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	defer out.Close()
	cfg, e := config.Load()
	if e != nil {
		return fmt.Errorf("configuration unavailable")
	}
	db, e := store.Open(cfg.DatabaseURL)
	if e != nil {
		return fmt.Errorf("database unavailable (connection details withheld)")
	}
	defer db.DB.Close()
	var admin bool
	if e = db.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM auth.users WHERE id=$1 AND role='admin' AND is_active)`, actor).Scan(&admin); e != nil {
		return e
	}
	if !admin {
		return fmt.Errorf("actor must be an active administrator")
	}
	if *rollback != "" {
		id, e := uuid.Parse(*rollback)
		if e != nil {
			return e
		}
		if !*apply {
			return fmt.Errorf("rollback requires -apply")
		}
		if e = db.RollbackChange(context.Background(), id, actor, "撤回题目备份恢复；保留完整历史"); e != nil {
			return e
		}
		return json.NewEncoder(out).Encode(map[string]any{"rolledBack": id})
	}
	if len(dirs) == 0 {
		return fmt.Errorf("at least one backup directory is required")
	}
	fmt.Println("Reading and checking backup data…")
	a, e := readArchive(dirs)
	if e != nil {
		return e
	}
	available, e := availableFiles(cfg, db.DB)
	if e != nil {
		return e
	}
	report, e := restore(context.Background(), db.DB, a, actor, available, *apply)
	if e != nil {
		return e
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if e = enc.Encode(report); e != nil {
		return e
	}
	if e = out.Sync(); e != nil {
		return e
	}
	missing, cases := 0, 0
	for _, p := range report.Problems {
		missing += p.MissingFiles
		cases += p.Cases
	}
	fmt.Printf("applied=%t problems=%d skipped=%d rows=%d historical_cases=%d missing_file_references=%d change_id=%s\n", report.Applied, len(report.Problems), len(report.Skipped), report.Rows, cases, missing, report.ChangeID)
	return nil
}

// A file is available only when both its current registry and UUID object exist.
// No registry entries are fabricated from the historical filenames.
func availableFiles(cfg config.Config, db *sql.DB) (map[uuid.UUID]bool, error) {
	client, e := minio.New(cfg.MinIOEndpoint, &minio.Options{Creds: credentials.NewStaticV4(cfg.MinIOAccessKey, cfg.MinIOSecretKey, ""), Secure: cfg.MinIOUseSSL})
	if e != nil {
		return nil, fmt.Errorf("object storage unavailable")
	}
	rows, e := db.Query(`SELECT id FROM storage.files WHERE deleted_at IS NULL AND object_key=id::text`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	found := map[uuid.UUID]bool{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for rows.Next() {
		var id uuid.UUID
		if e = rows.Scan(&id); e != nil {
			return nil, e
		}
		_, e = client.StatObject(ctx, cfg.MinIOBucket, id.String(), minio.StatObjectOptions{})
		if e == nil {
			found[id] = true
		} else if minio.ToErrorResponse(e).StatusCode != 404 {
			return nil, fmt.Errorf("object storage verification failed")
		}
	}
	return found, rows.Err()
}

func restore(ctx context.Context, db *sql.DB, a *archive, actor uuid.UUID, available map[uuid.UUID]bool, apply bool) (restoreReport, error) {
	report := restoreReport{RunID: uuid.NewString(), Backups: a.Hashes, Problems: []restoredProblem{}, Skipped: []string{}}
	reason := "题目备份恢复 " + report.RunID + "；按当前结构转换语言、版本与测试点；未恢复旧账号或旧数据库结构"
	u, e := store.BeginUnit(db, ctx, apply, actor, "restore_problem_backup", reason)
	if e != nil {
		return report, e
	}
	defer u.Tx.Rollback()
	rows := []store.Row{}
	banks, e := u.Load("problem.banks", "")
	if e != nil {
		return report, e
	}
	rows = append(rows, banks...)
	bankBySlug := map[string]uuid.UUID{}
	var primary uuid.UUID
	for _, r := range banks {
		b, e := store.DecodeRow[problem.Bank](r)
		if e != nil {
			return report, e
		}
		bankBySlug[b.Slug] = b.ID
		if b.IsPrimary {
			primary = b.ID
		}
	}
	if primary == uuid.Nil {
		return report, fmt.Errorf("current catalog has no primary bank")
	}
	mappedBanks := map[uuid.UUID]uuid.UUID{}
	for id, b := range a.Banks {
		if current, ok := bankBySlug[b.Slug]; ok {
			mappedBanks[id] = current
			continue
		}
		b.IsPrimary = false
		mappedBanks[id] = id
		bankBySlug[b.Slug] = id
		rows = append(rows, store.NewRow("problem.banks", "", id.String(), b))
	}
	tags, e := u.Load("problem.tags", "")
	if e != nil {
		return report, e
	}
	rows = append(rows, tags...)
	knownTags := map[string]bool{}
	for _, t := range tags {
		knownTags[t.ID] = true
	}
	for k, t := range a.Tags {
		if !knownTags[k] {
			rows = append(rows, store.NewRow("problem.tags", "", k, t))
		}
	}
	// Include current problems unchanged; even hidden IDs/old slugs are reserved.
	existing, e := u.Load("problem.problems", "")
	if e != nil {
		return report, e
	}
	rows = append(rows, existing...)
	occupiedIDs, occupiedSlugs := map[string]bool{}, map[string]bool{}
	q, e := u.Tx.QueryContext(ctx, `SELECT id,data->'problem'->>'slug' FROM problem.problems`)
	if e != nil {
		return report, e
	}
	for q.Next() {
		var id, slug string
		if e = q.Scan(&id, &slug); e != nil {
			q.Close()
			return report, e
		}
		occupiedIDs[id] = true
		occupiedSlugs[slug] = true
	}
	e = q.Err()
	q.Close()
	if e != nil {
		return report, e
	}
	// Never overwrite an orphan/hidden history row, including after a rollback.
	reserved := map[string]bool{}
	for _, table := range []string{"problem.revisions", "problem.drafts", "problem.testdata"} {
		q, e := u.Tx.QueryContext(ctx, `SELECT parent_id FROM `+table)
		if e != nil {
			return report, e
		}
		for q.Next() {
			var parent string
			if e = q.Scan(&parent); e != nil {
				q.Close()
				return report, e
			}
			reserved[parent] = true
		}
		e = q.Err()
		q.Close()
		if e != nil {
			return report, e
		}
	}
	ids := make([]uuid.UUID, 0, len(a.Problems))
	for id := range a.Problems {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return a.Problems[ids[i]].Problem.Slug < a.Problems[ids[j]].Problem.Slug })
	now := time.Now().UTC()
	for _, id := range ids {
		p := a.Problems[id]
		if occupiedIDs[id.String()] || occupiedSlugs[p.Problem.Slug] {
			report.Skipped = append(report.Skipped, p.Problem.Slug)
			continue
		}
		if reserved[id.String()] {
			return report, fmt.Errorf("existing history reserves problem %s", p.Problem.Slug)
		}
		bank := mappedBanks[p.Problem.BankID]
		if bank == uuid.Nil {
			bank = primary
		}
		converted, item, e := problemRows(p, a.Testdata[id], actor, bank, available, now)
		if e != nil {
			return report, e
		}
		// Run every historical/current statement and judge configuration through
		// today's business validator, with no DB or file-writing callbacks.
		for _, r := range converted {
			if r.Table != "problem.revisions" {
				continue
			}
			var rev problem.Revision
			if e = json.Unmarshal(r.Raw, &rev); e != nil {
				return report, e
			}
			validator := problem.NewService(nil)
			_, e = validator.CreateProblem(actor, problem.ProblemInput{Slug: p.Problem.Slug, Branches: rev.Branches, TypeCode: rev.TypeCode, TypeConfig: rev.TypeConfig, Visibility: rev.Visibility, TimeLimitMS: rev.TimeLimitMS, MemoryLimitKB: rev.MemoryLimitKB, Languages: p.Problem.Languages, Reason: rev.Reason})
			if e != nil {
				return report, fmt.Errorf("current validation rejected %s revision %d: %w", p.Problem.Slug, rev.RevisionNo, e)
			}
		}
		rows = append(rows, converted...)
		report.Problems = append(report.Problems, item)
	}
	report.Rows = len(rows) - len(banks) - len(tags) - len(existing)
	if len(report.Problems) == 0 {
		return report, nil
	}
	if !apply {
		return report, nil
	}
	fmt.Printf("Committing %d problems with immutable history…\n", len(report.Problems))
	if e = u.Save(rows); e != nil {
		return report, e
	}
	report.Applied = true
	e = db.QueryRowContext(ctx, `SELECT DISTINCT change_id FROM audit.row_history WHERE action='restore_problem_backup' AND reason=$1`, reason).Scan(&report.ChangeID)
	return report, e
}
