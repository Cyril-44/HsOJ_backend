// One-time, offline conversion. Legacy formats are read only by this command.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"regexp"
	"sort"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
	"hsoj/internal/storage"
	"hsoj/internal/store"
)

type legacyFile struct {
	ID       string     `json:"id"`
	Category string     `json:"category"`
	Slug     string     `json:"problem_slug"`
	Path     string     `json:"path"`
	Size     int64      `json:"size_bytes"`
	Updated  time.Time  `json:"updated_at"`
	Deleted  *time.Time `json:"deleted_at"`
}
type event struct {
	Revision  int64           `json:"revision"`
	File      legacyFile      `json:"file"`
	Raw       json.RawMessage `json:"raw"`
	At        time.Time       `json:"at"`
	Operation uuid.UUID       `json:"operation"`
	Actor     uuid.UUID       `json:"actor"`
	Action    string          `json:"action"`
	Reason    string          `json:"reason"`
}
type report struct {
	Files          []json.RawMessage `json:"registryBefore"`
	History        []event           `json:"legacyHistory"`
	ProblemCount   int               `json:"problemCount"`
	OperationCount int               `json:"operationCount"`
	EntryCount     int               `json:"entryCount"`
	Applied        bool              `json:"applied"`
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "file history update failed:", err)
		os.Exit(1)
	}
}
func run(args []string) error {
	flags := flag.NewFlagSet("update-problem-file-history", flag.ContinueOnError)
	apply := flags.Bool("apply", false, "commit conversion (stop API first); default validates without writes")
	backup := flags.String("backup", "", "new private JSON backup/report path (required)")
	schema := flags.String("schema", "db/schema.sql", "current schema SQL")
	appRole := flags.String("app-role", "", "grant the API role SELECT/INSERT on the two new history tables")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *appRole != "" && !regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`).MatchString(*appRole) {
		return fmt.Errorf("invalid API role name")
	}
	if *backup == "" {
		return fmt.Errorf("-backup is required")
	}
	out, err := os.OpenFile(*backup, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("configuration unavailable")
	}
	db, err := store.Open(cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("database unavailable (connection details withheld)")
	}
	defer db.DB.Close()
	ctx := context.Background()
	tx, err := db.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`SELECT pg_advisory_xact_lock(742103); LOCK TABLE storage.files,storage.file_history IN ACCESS EXCLUSIVE MODE`); err != nil {
		return err
	}
	var exists bool
	if err = tx.QueryRow(`SELECT to_regclass('storage.problem_file_revisions') IS NOT NULL`).Scan(&exists); err != nil {
		return err
	}
	if exists {
		var count int
		if err = tx.QueryRow(`SELECT count(*) FROM storage.problem_file_revisions`).Scan(&count); err != nil {
			return err
		}
		if count > 0 {
			return fmt.Errorf("whole-problem history already exists; conversion cannot be repeated")
		}
	}
	var actor uuid.UUID
	if err = tx.QueryRow(`SELECT id FROM auth.users WHERE role='admin' AND is_active ORDER BY created_at,id LIMIT 1`).Scan(&actor); err != nil {
		return fmt.Errorf("an active administrator is required for importing unlabelled legacy records")
	}
	r := report{Files: []json.RawMessage{}, History: []event{}}
	current := map[string]legacyFile{}
	rows, err := tx.Query(`SELECT to_jsonb(f) FROM storage.files f WHERE category='problem_file' ORDER BY problem_slug,created_at,id`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var raw []byte
		if err = rows.Scan(&raw); err != nil {
			rows.Close()
			return err
		}
		var f legacyFile
		if err = json.Unmarshal(raw, &f); err != nil {
			rows.Close()
			return err
		}
		current[f.ID] = f
		r.Files = append(r.Files, append(json.RawMessage{}, raw...))
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	rows, err = tx.Query(`SELECT h.revision,h.data,h.occurred_at FROM storage.file_history h JOIN storage.files f ON f.id=h.file_id WHERE f.category='problem_file' ORDER BY f.problem_slug,h.occurred_at,h.revision`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var e event
		if err = rows.Scan(&e.Revision, &e.Raw, &e.At); err != nil {
			rows.Close()
			return err
		}
		if err = json.Unmarshal(e.Raw, &e.File); err != nil {
			rows.Close()
			return err
		}
		e.Actor = actor
		e.Action = "baseline"
		e.Reason = "导入旧文件历史：原格式未保存完整操作边界；相邻 2 秒内记录合并，原始逐文件审计保留"
		r.History = append(r.History, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	// Batch deletion was already committed in one transaction with an audit
	// event, so its exact operation, actor and reason can be retained.
	type audited struct {
		ID, Actor uuid.UUID
		Reason    string
	}
	audits := map[string]audited{}
	rows, err = tx.Query(`SELECT id,actor_id,target_id,reason,occurred_at FROM audit.events WHERE source='problem' AND action='file_delete_batch' ORDER BY occurred_at`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var a audited
		var slug string
		var at time.Time
		if err = rows.Scan(&a.ID, &a.Actor, &slug, &a.Reason, &at); err != nil {
			rows.Close()
			return err
		}
		audits[slug+"/"+at.UTC().Format(time.RFC3339Nano)] = a
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for i := range r.History {
		e := &r.History[i]
		if a, ok := audits[e.File.Slug+"/"+e.At.UTC().Format(time.RFC3339Nano)]; ok {
			e.Operation = a.ID
			e.Actor = a.Actor
			e.Reason = a.Reason
			e.Action = "delete"
		}
	}
	groups := map[string][][]event{}
	for _, e := range r.History {
		list := groups[e.File.Slug]
		join := false
		if len(list) > 0 {
			prev := list[len(list)-1]
			last := prev[len(prev)-1]
			join = (e.Operation != uuid.Nil && e.Operation == last.Operation) || (e.Operation == uuid.Nil && last.Action == "baseline" && e.At.Sub(last.At) <= 2*time.Second)
		}
		if !join {
			if e.Operation == uuid.Nil {
				e.Operation = uuid.New()
			}
			list = append(list, []event{e})
		} else {
			e.Operation = list[len(list)-1][0].Operation
			list[len(list)-1] = append(list[len(list)-1], e)
		}
		groups[e.File.Slug] = list
	}
	// A registry row without a trigger record is explicitly included in a final
	// import snapshot; normal business reads never repair or infer old data.
	bySlug := map[string][]legacyFile{}
	for _, f := range current {
		bySlug[f.Slug] = append(bySlug[f.Slug], f)
	}
	slugs := make([]string, 0, len(bySlug))
	for slug := range bySlug {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)
	if *apply {
		raw, err := os.ReadFile(*schema)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(string(raw)); err != nil {
			return err
		}
		if *appRole != "" {
			if _, err = tx.Exec(`GRANT SELECT,INSERT ON storage.problem_file_revisions,storage.problem_file_entries TO "` + *appRole + `"`); err != nil {
				return err
			}
		}
	}
	for _, slug := range slugs {
		state := map[string]legacyFile{}
		previous := map[string]legacyFile{}
		number := int64(0)
		list := groups[slug]
		final := []event{}
		for _, f := range bySlug[slug] {
			final = append(final, event{File: f, At: time.Now().UTC(), Actor: actor, Action: "baseline", Operation: uuid.Nil, Reason: "导入当前文件列表，校验并补齐旧注册表"})
		}
		list = append(list, final)
		for _, batch := range list {
			for _, e := range batch {
				state[e.File.ID] = e.File
			}
			next := visible(state)
			changes := diff(previous, next)
			if len(changes) == 0 && number > 0 {
				continue
			}
			number++
			r.OperationCount++
			r.EntryCount += len(next)
			e := batch[len(batch)-1]
			operation := e.Operation
			if operation == uuid.Nil {
				operation = uuid.New()
			}
			if *apply {
				raw, _ := json.Marshal(changes)
				id := uuid.New()
				if _, err = tx.Exec(`INSERT INTO storage.problem_file_revisions(id,problem_slug,revision_no,operation_id,action,actor_id,reason,file_count,changes,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, id, slug, number, operation, e.Action, e.Actor, e.Reason, len(next), raw, e.At); err != nil {
					return err
				}
				ids := []string{}
				paths := []string{}
				for name, f := range next {
					ids = append(ids, f.ID)
					paths = append(paths, name)
				}
				if _, err = tx.Exec(`INSERT INTO storage.problem_file_entries(revision_id,file_id,path) SELECT $1,id::uuid,path FROM unnest($2::text[],$3::text[]) AS input(id,path)`, id, ids, paths); err != nil {
					return err
				}
			}
			previous = next
		}
		r.ProblemCount++
	}
	// Write and sync the private backup before mutating old visibility flags or
	// committing any schema/history changes. Never touch MinIO object contents.
	r.Applied = *apply
	if err = json.NewEncoder(out).Encode(r); err != nil {
		return err
	}
	if err = out.Sync(); err != nil {
		return err
	}
	if *apply {
		if _, err = tx.Exec(`UPDATE storage.files SET deleted_at=NULL WHERE category='problem_file' AND deleted_at IS NOT NULL`); err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
	}
	fmt.Printf("Validated %d problems, %d operations, %d snapshot entries; applied=%t. Private backup/report: %s\n", r.ProblemCount, r.OperationCount, r.EntryCount, *apply, *backup)
	return nil
}
func visible(state map[string]legacyFile) map[string]legacyFile {
	out := map[string]legacyFile{}
	for _, f := range state {
		if f.Deleted != nil {
			continue
		}
		old, ok := out[f.Path]
		if !ok || f.Updated.After(old.Updated) || (f.Updated.Equal(old.Updated) && f.ID > old.ID) {
			out[f.Path] = f
		}
	}
	return out
}
func diff(before, after map[string]legacyFile) []storage.ProblemFileChange {
	out := []storage.ProblemFileChange{}
	v := func(f legacyFile) *storage.ProblemFileVersion {
		return &storage.ProblemFileVersion{FileID: f.ID, Path: f.Path, Size: f.Size}
	}
	for name, f := range after {
		old, ok := before[name]
		if ok && old.ID == f.ID {
			continue
		}
		c := storage.ProblemFileChange{Kind: "add", After: v(f)}
		if ok {
			c.Kind = "replace"
			c.Before = v(old)
		}
		out = append(out, c)
	}
	for name, f := range before {
		if _, ok := after[name]; !ok {
			out = append(out, storage.ProblemFileChange{Kind: "delete", Before: v(f)})
		}
	}
	return out
}
