// Rename a problem identity without rewriting immutable content/file/judge history.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	teamModel "hsoj/internal/team"
)

func rename(ctx context.Context, db *sql.DB, from, to string, apply bool) error {
	pattern := regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,127}$`)
	if !pattern.MatchString(from) || !pattern.MatchString(to) || from == to {
		return errors.New("provide distinct valid --from and --to identifiers")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(742103)`); err != nil {
		return err
	}
	var id, actor, head, published uuid.UUID
	var before []byte
	err = tx.QueryRowContext(ctx, `SELECT id,owner_id,current_revision_id,COALESCE(published_revision_id,'00000000-0000-0000-0000-000000000000'),to_jsonb(p) FROM problem.problems p WHERE slug=$1 AND deleted_at IS NULL FOR UPDATE`, from).Scan(&id, &actor, &head, &published, &before)
	if err != nil {
		return err
	}
	var exists bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM problem.problems WHERE slug=$1)`, to).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return errors.New("target identifier already exists")
	}
	// In-flight translations still address their original slug. Contest links
	// are updated below in this same transaction, with normal immutable audits.
	var linked int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM translate.tasks WHERE deleted_at IS NULL AND parent_id=$1 AND data->>'status' IN ('queued','running')`, from).Scan(&linked); err != nil {
		return err
	}
	if linked > 0 {
		return errors.New("pending translations must finish before renaming")
	}
	type contestLink struct {
		id, parent string
		raw        []byte
	}
	contests := []contestLink{}
	rows, err := tx.QueryContext(ctx, `SELECT id,parent_id,data FROM contest.contests WHERE deleted_at IS NULL AND EXISTS(SELECT 1 FROM jsonb_array_elements(data->'problems') p WHERE p->>'problemSlug'=$1) FOR UPDATE`, from)
	if err != nil {
		return err
	}
	for rows.Next() {
		var c contestLink
		if err = rows.Scan(&c.id, &c.parent, &c.raw); err != nil {
			rows.Close()
			return err
		}
		contests = append(contests, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	var count int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM storage.files WHERE problem_slug=$1`, from).Scan(&count); err != nil {
		return err
	}
	fmt.Printf("%s -> %s; same problem UUID %s; %d file bindings; %d contest links; immutable histories retained\n", from, to, id, count, len(contests))
	if !apply {
		return nil
	}
	operation, revision := uuid.New(), uuid.New()
	reason := "rename problem " + from + " to " + to
	_, err = tx.ExecContext(ctx, `INSERT INTO problem.revisions(id,problem_id,revision_no,content_id,testdata_id,file_manifest_id,action,operation_id,state,created_by,reason,created_at,published_at)
 SELECT $1,r.problem_id,(SELECT max(revision_no)+1 FROM problem.revisions WHERE problem_id=r.problem_id),r.content_id,r.testdata_id,r.file_manifest_id,'rename',$2,r.state,$3,$4,now(),CASE WHEN r.published_at IS NOT NULL THEN now() END FROM problem.revisions r WHERE r.id=$5`, revision, operation, actor, reason, head)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE problem.problems SET slug=$2,current_revision_id=$3,published_revision_id=CASE WHEN published_revision_id=$4 THEN $3 ELSE published_revision_id END,updated_at=now() WHERE id=$1`, id, to, revision, head)
	if err != nil {
		return err
	}
	var after []byte
	if err = tx.QueryRowContext(ctx, `SELECT to_jsonb(p) FROM problem.problems p WHERE id=$1`, id).Scan(&after); err != nil {
		return err
	}
	detail, _ := json.Marshal(map[string]any{"problemId": id, "from": from, "to": to, "fileBindings": count})
	_, err = tx.ExecContext(ctx, `INSERT INTO audit.events(id,source,action,actor_id,target_type,target_id,summary,reason,detail)VALUES($1,'problem','rename',$2,'problem',$3,'rename problem identifier',$4,$5)`, operation, actor, to, reason, detail)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit.row_history(change_id,table_name,parent_id,entity_id,before_data,after_data,actor_id,action,reason)VALUES($1,'problem.problems','',$2,$3,$4,$5,'rename',$6)`, operation, id.String(), before, after, actor, reason)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `WITH previous AS MATERIALIZED(SELECT id,to_jsonb(f) data FROM storage.files f WHERE problem_slug=$1),changed AS(UPDATE storage.files f SET problem_slug=$2,updated_at=now() FROM previous p WHERE f.id=p.id RETURNING f.id,to_jsonb(f) data)
 INSERT INTO audit.row_history(change_id,table_name,parent_id,entity_id,before_data,after_data,actor_id,action,reason)SELECT $3,'storage.files','',p.id::text,p.data,c.data,$4,'rename_problem',$5 FROM previous p JOIN changed c ON c.id=p.id`, from, to, operation, actor, reason)
	if err != nil {
		return err
	}
	for _, c := range contests {
		var document map[string]json.RawMessage
		if err = json.Unmarshal(c.raw, &document); err != nil {
			return err
		}
		var problems []map[string]json.RawMessage
		if err = json.Unmarshal(document["problems"], &problems); err != nil {
			return err
		}
		for _, p := range problems {
			var slug string
			if err = json.Unmarshal(p["problemSlug"], &slug); err != nil {
				return err
			}
			if slug == from {
				p["problemSlug"], _ = json.Marshal(to)
			}
		}
		document["problems"], err = json.Marshal(problems)
		if err != nil {
			return err
		}
		raw, err := json.Marshal(document)
		if err != nil {
			return err
		}
		var configVersion int
		if err = json.Unmarshal(document["configVersion"], &configVersion); err != nil || configVersion < 1 {
			return fmt.Errorf("contest %s has no valid current config version", c.id)
		}
		configVersion++
		document["configVersion"], _ = json.Marshal(configVersion)
		raw, err = json.Marshal(document)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE contest.contests SET data=$3,updated_at=now() WHERE parent_id=$1 AND id=$2`, c.parent, c.id, raw); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO audit.row_history(change_id,table_name,parent_id,entity_id,before_data,after_data,actor_id,action,reason)VALUES($1,'contest.contests',$2,$3,$4,$5,$6,'rename_problem',$7)`, operation, c.parent, c.id, c.raw, raw, actor, reason); err != nil {
			return err
		}
		var previousRevision int
		if err = tx.QueryRowContext(ctx, `SELECT COALESCE(max(revision_no),0) FROM contest.config_revisions WHERE contest_id=$1`, c.id).Scan(&previousRevision); err != nil {
			return err
		}
		if previousRevision+1 != configVersion {
			return fmt.Errorf("contest %s config history is out of sync: current=%d history=%d", c.id, configVersion-1, previousRevision)
		}
		var contest teamModel.Contest
		if err = json.Unmarshal(raw, &contest); err != nil {
			return err
		}
		config := teamModel.ContestConfig{
			Name: contest.Name, Description: contest.Description, StartsAt: contest.StartsAt, EndsAt: contest.EndsAt,
			Format: contest.Format, ScoreBasis: contest.ScoreBasis, ScoreboardVisibility: contest.ScoreboardVisibility,
			OwnScoreVisible: contest.OwnScoreVisible, FreezeMinutes: contest.FreezeMinutes,
			PenaltyMinutes: contest.PenaltyMinutes, PenaltyMode: contest.PenaltyMode,
			MaxSubmissionsPerProblem: contest.MaxSubmissionsPerProblem, Problems: contest.Problems,
		}
		configData, err := json.Marshal(config)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO contest.config_revisions(id,contest_id,revision_no,data,actor_id,reason) VALUES($1,$2,$3,$4,$5,$6)`, uuid.New(), c.id, configVersion, configData, actor, reason); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func main() {
	from := flag.String("from", "", "current identifier")
	to := flag.String("to", "", "new identifier")
	apply := flag.Bool("apply", false, "write the audited rename (default: preflight only)")
	flag.Parse()
	dsn := os.Getenv("DATABASE_URL")
	if strings.TrimSpace(dsn) == "" {
		fmt.Fprintln(os.Stderr, "set DATABASE_URL; stop API writes before --apply")
		os.Exit(2)
	}
	db, err := sql.Open("pgx", dsn)
	if err == nil {
		defer db.Close()
		err = rename(context.Background(), db, *from, *to, *apply)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "rename stopped:", err)
		os.Exit(1)
	}
}
