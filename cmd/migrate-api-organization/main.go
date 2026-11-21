// Command migrate-api-organization performs the one-time legacy domain to team/site conversion.
// The source is only read; all target DDL and data changes share one target transaction.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"hsoj/api"
)

const rootID = "00000000-0000-0000-0000-000000000000"
const supportedOverrideMask int64 = (1 << 3) | (1 << 5) | (1 << 7) | (1 << 8) | (1 << 9) | (1 << 10) | (1 << 11) | (1 << 12) | (1 << 13) | (1 << 14) | (1 << 15) | (1 << 16) | (1 << 17)

type tableSpec struct{ source, target string }
type report struct {
	StartedAt      time.Time        `json:"startedAt"`
	FinishedAt     time.Time        `json:"finishedAt"`
	Applied        bool             `json:"applied"`
	SourceDatabase string           `json:"sourceDatabase"`
	TargetDatabase string           `json:"targetDatabase"`
	SourceTables   map[string]int64 `json:"sourceTables"`
	TargetTables   map[string]int64 `json:"targetTables"`
	Warnings       []string         `json:"warnings,omitempty"`
	Blockers       []string         `json:"blockers,omitempty"`
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "organization migration failed:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("migrate-api-organization", flag.ContinueOnError)
	apply := flags.Bool("apply", false, "apply the migration; default performs read-only preflight")
	schema := flags.String("schema", "db/schema.sql", "canonical fresh-database schema")
	reportPath := flags.String("report", "", "new private JSON report path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *reportPath == "" {
		return errors.New("--report is required")
	}
	sourceURL, targetURL := os.Getenv("SOURCE_DATABASE_URL"), os.Getenv("TARGET_DATABASE_URL")
	if sourceURL == "" || targetURL == "" {
		return errors.New("SOURCE_DATABASE_URL and TARGET_DATABASE_URL are required")
	}
	if sourceURL == targetURL {
		return errors.New("source and target URLs must differ")
	}
	rf, err := os.OpenFile(*reportPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errors.New("report path must be new and writable")
	}
	defer rf.Close()
	res := &report{StartedAt: time.Now().UTC(), SourceTables: map[string]int64{}, TargetTables: map[string]int64{}}
	defer func() { res.FinishedAt = time.Now().UTC(); _ = json.NewEncoder(rf).Encode(res) }()
	source, err := pgx.Connect(ctx, sourceURL)
	if err != nil {
		return errors.New("source PostgreSQL unavailable")
	}
	defer source.Close(ctx)
	target, err := pgx.Connect(ctx, targetURL)
	if err != nil {
		return errors.New("target PostgreSQL unavailable")
	}
	defer target.Close(ctx)
	if err = databaseIdentity(ctx, source, target, res); err != nil {
		return err
	}
	src, err := source.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer src.Rollback(ctx)
	if err = countSource(ctx, src, res); err != nil {
		return err
	}
	for _, excluded := range []string{"auth.account_history", "domain.team_invitation_revisions", "storage.drive_share_revisions", "storage.drive_share_revision_entries", "storage.drive_share_revision_selections"} {
		if n := res.SourceTables[excluded]; n > 0 {
			res.Warnings = append(res.Warnings, fmt.Sprintf("intentionally excluded %d rows from %s; only current configuration is copied", n, excluded))
		}
	}
	for _, current := range []string{"auth.login_settings", "auth.recaptcha_settings", "storage.file_import_domain_revisions"} {
		if n := res.SourceTables[current]; n > 1 {
			res.Warnings = append(res.Warnings, fmt.Sprintf("intentionally omitted %d historical rows from %s; copied only current value", n-1, current))
		}
	}
	if err = requireSourceTables(ctx, src); err != nil {
		res.Blockers = append(res.Blockers, err.Error())
		return err
	}
	if err = preflightRootMappings(ctx, src, res); err != nil {
		res.Blockers = append(res.Blockers, err.Error())
		return err
	}
	var targetTables int
	if err = target.QueryRow(ctx, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname NOT IN ('pg_catalog','information_schema') AND c.relkind IN ('r','p','v','m','S','f')`).Scan(&targetTables); err != nil {
		return err
	}
	if targetTables != 0 {
		return errors.New("target must have no user tables; repeated conversion is refused")
	}
	if err = preflightStatementRefs(ctx, src, res); err != nil {
		return err
	}
	if !*apply {
		fmt.Printf("Preflight passed: %d source tables counted; target untouched.\n", len(res.SourceTables))
		return nil
	}
	ddl, err := os.ReadFile(*schema)
	if err != nil {
		return errors.New("cannot read fresh schema")
	}
	dst, err := target.Begin(ctx)
	if err != nil {
		return err
	}
	defer dst.Rollback(ctx)
	if _, err = dst.Exec(ctx, string(ddl)); err != nil {
		return fmt.Errorf("fresh schema: %w", err)
	}
	if err = migrateTables(ctx, src, dst, res); err != nil {
		return err
	}
	if err = backfillPreferences(ctx, dst); err != nil {
		return err
	}
	if err = migrateRecaptcha(ctx, src, dst); err != nil {
		return err
	}
	if err = migrateRequestEvents(ctx, src, dst); err != nil {
		return err
	}
	if err = resetSequences(ctx, dst); err != nil {
		return err
	}
	if _, err = dst.Exec(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
		return fmt.Errorf("target reference verification: %w", err)
	}
	if err = verifyCopiedCounts(ctx, src, dst, res); err != nil {
		return err
	}
	if err = dst.Commit(ctx); err != nil {
		return err
	}
	res.Applied = true
	fmt.Println("Migration committed atomically; source database remains unchanged.")
	return nil
}

func databaseIdentity(ctx context.Context, source, target *pgx.Conn, res *report) error {
	const q = `SELECT current_database()||':'||(SELECT oid::text FROM pg_database WHERE datname=current_database())||':'||COALESCE(inet_server_addr()::text,'unix:'||current_setting('unix_socket_directories'))||':'||current_setting('port')`
	if err := source.QueryRow(ctx, q).Scan(&res.SourceDatabase); err != nil {
		return err
	}
	if err := target.QueryRow(ctx, q).Scan(&res.TargetDatabase); err != nil {
		return err
	}
	if res.SourceDatabase == res.TargetDatabase {
		return errors.New("source and target resolve to the same database")
	}
	return nil
}

func countSource(ctx context.Context, db interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}, res *report) error {
	rows, err := db.Query(ctx, `SELECT table_schema||'.'||table_name FROM information_schema.tables WHERE table_schema=ANY($1::text[]) AND table_type='BASE TABLE' ORDER BY 1`, []string{"auth", "domain", "problem", "content", "judge", "translate", "storage", "audit"})
	if err != nil {
		return err
	}
	var names []string
	for rows.Next() {
		var n string
		if err = rows.Scan(&n); err != nil {
			rows.Close()
			return err
		}
		names = append(names, n)
	}
	rows.Close()
	for _, n := range names {
		var count int64
		if err = db.QueryRow(ctx, `SELECT count(*) FROM `+ident(n).Sanitize()).Scan(&count); err != nil {
			return err
		}
		res.SourceTables[n] = count
	}
	return nil
}

func requireSourceTables(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) error {
	for _, table := range []string{"auth.users", "domain.domains", "domain.members", "domain.blacklists", "domain.invites", "domain.join_requests", "domain.global_overrides", "domain.domain_overrides", "domain.contests", "domain.participants", "problem.problems", "problem.content_versions", "problem.revisions", "problem.acl_revisions", "problem.acl_entries", "storage.files", "judge.submissions", "audit.events", "audit.row_history"} {
		var ok bool
		if err := db.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("source is not the expected legacy schema: missing %s", table)
		}
	}
	return nil
}

func tablePlan() []tableSpec {
	return []tableSpec{
		{"auth.users", "auth.users"}, {"auth.profile_revisions", "auth.profile_revisions"}, {"auth.sessions", "auth.sessions"}, {"auth.captcha_verifications", "auth.captcha_verifications"},
		{"domain.domains", "team.teams"}, {"domain.members", "team.members"}, {"domain.blacklists", "team.blacklists"}, {"domain.invites", "team.invites"}, {"domain.join_requests", "team.join_requests"}, {"domain.global_overrides", "auth.user_overrides"}, {"domain.domain_overrides", "team.user_overrides"}, {"domain.team_invitations", "team.invitations"},
		{"domain.contests", "contest.contests"}, {"domain.participants", "contest.participants"}, {"domain.contest_acl_revisions", "contest.acl_revisions"}, {"domain.contest_acl_entries", "contest.acl_entries"}, {"domain.contest_invitations", "contest.invitations"}, {"domain.contest_invitation_revisions", "contest.invitation_revisions"}, {"domain.contest_invitation_acceptances", "contest.invitation_acceptances"}, {"domain.contest_invitation_attempts", "contest.invitation_attempts"},
		{"problem.banks", "problem.banks"}, {"problem.types", "problem.types"}, {"problem.tags", "problem.tags"}, {"storage.files", "storage.files"}, {"storage.file_history", "storage.file_history"}, {"storage.problem_file_revisions", "storage.problem_file_revisions"}, {"storage.problem_file_entries", "storage.problem_file_entries"}, {"problem.problems", "problem.problems"}, {"problem.content_versions", "problem.content_versions"}, {"problem.testdata", "problem.testdata"}, {"problem.revisions", "problem.revisions"}, {"problem.acl_revisions", "problem.acl_revisions"}, {"problem.acl_entries", "problem.acl_entries"}, {"problem.sets", "problem.sets"}, {"problem.set_revisions", "problem.set_revisions"}, {"problem.set_revision_entries", "problem.set_revision_entries"},
		{"storage.drives", "storage.drives"}, {"storage.drive_operations", "storage.drive_operations"}, {"storage.drive_operation_entries", "storage.drive_operation_entries"}, {"storage.drive_pending_uploads", "storage.drive_pending_uploads"},
		{"content.posts", "content.posts"}, {"content.post_revisions", "content.post_revisions"}, {"content.comments", "content.comments"}, {"content.comment_revisions", "content.comment_revisions"}, {"content.discussions", "content.discussions"}, {"content.discussion_revisions", "content.discussion_revisions"}, {"content.floors", "content.floors"}, {"content.floor_revisions", "content.floor_revisions"}, {"content.operations", "content.operations"}, {"content.pastes", "content.pastes"}, {"content.paste_revisions", "content.paste_revisions"},
		{"community.favorites", "community.favorites"}, {"community.favorite_revisions", "community.favorite_revisions"}, {"community.chat_conversations", "community.chat_conversations"}, {"community.chat_messages", "community.chat_messages"}, {"community.chat_outbox", "community.chat_outbox"},
		{"judge.submissions", "judge.submissions"}, {"judge.revisions", "judge.revisions"}, {"judge.jobs", "judge.jobs"}, {"judge.artifacts", "judge.artifacts"}, {"judge.idempotency", "judge.idempotency"}, {"judge.outbox", "judge.outbox"}, {"judge.sample_results", "judge.sample_results"}, {"translate.tasks", "translate.tasks"}, {"translate.config", "translate.config"}, {"audit.events", "audit.events"}, {"audit.row_history", "audit.row_history"},
	}
}

func migrateTables(ctx context.Context, src, dst pgx.Tx, res *report) error {
	if _, err := dst.Exec(ctx, `ALTER TABLE storage.files DISABLE TRIGGER record_file_history`); err != nil {
		return err
	}
	defer dst.Exec(ctx, `ALTER TABLE storage.files ENABLE TRIGGER record_file_history`)
	for _, spec := range tablePlan() {
		if _, ok := res.SourceTables[spec.source]; !ok {
			continue
		}
		if spec.source == "domain.domains" {
			if err := copyTeamsAndHomepage(ctx, src, dst, res); err != nil {
				return err
			}
			continue
		}
		if spec.source == "domain.team_invitations" {
			if err := copyTeamInvitations(ctx, src, dst); err != nil {
				return err
			}
			continue
		}
		if spec.source == "domain.contests" {
			if err := copyProjected(ctx, src, dst, spec.source, spec.target, nil); err != nil {
				return fmt.Errorf("copy %s: %w", spec.source, err)
			}
			if err := backfillContestDeleteMetadata(ctx, src, dst); err != nil {
				return err
			}
			continue
		}
		switch spec.source {
		case "domain.domain_overrides":
			if err := copyRootOverrides(ctx, src, dst); err != nil {
				return err
			}
			if err := copyTeamScoped(ctx, src, dst, spec.source, spec.target); err != nil {
				return err
			}
			continue
		case "domain.members", "domain.blacklists", "domain.invites", "domain.join_requests":
			if err := copyTeamScoped(ctx, src, dst, spec.source, spec.target); err != nil {
				return err
			}
			continue
		}
		if spec.source == "content.pastes" {
			if err := copyPastes(ctx, src, dst); err != nil {
				return err
			}
			continue
		}
		if spec.source == "problem.acl_entries" || spec.source == "domain.contest_acl_entries" {
			if err := copyACL(ctx, src, dst, spec.source, spec.target); err != nil {
				return err
			}
			continue
		}
		if err := copyProjected(ctx, src, dst, spec.source, spec.target, nil); err != nil {
			return fmt.Errorf("copy %s: %w", spec.source, err)
		}
	}
	if err := copyDriveShares(ctx, src, dst); err != nil {
		return err
	}
	if _, ok := res.SourceTables["storage.drive_share_rate_limits"]; ok {
		if err := copyProjected(ctx, src, dst, "storage.drive_share_rate_limits", "storage.drive_share_rate_limits", nil); err != nil {
			return err
		}
	}
	if err := copyCurrentSettings(ctx, src, dst); err != nil {
		return err
	}
	if err := seedTeamProfiles(ctx, dst); err != nil {
		return err
	}
	if err := backfillProblemSections(ctx, dst); err != nil {
		return err
	}
	if err := backfillContestConfigs(ctx, dst); err != nil {
		return err
	}
	if err := bindStatementAttachments(ctx, dst, res); err != nil {
		return err
	}
	return nil
}

func backfillContestDeleteMetadata(ctx context.Context, src, dst pgx.Tx) error {
	rows, err := src.Query(ctx, `SELECT c.id,c.data->>'deletedAt',h.actor_id::text,h.reason
FROM domain.contests c
JOIN LATERAL (
 SELECT actor_id,reason
 FROM audit.row_history
 WHERE table_name='domain.contests' AND action='DeleteContest' AND entity_id=c.id
   AND after_data->>'deletedAt'=c.data->>'deletedAt'
 ORDER BY occurred_at DESC,id DESC LIMIT 1
) h ON true
WHERE COALESCE(c.data->>'deletedAt','')<>''`)
	if err != nil {
		return fmt.Errorf("read legacy contest deletion metadata: %w", err)
	}
	type deletion struct{ id, deletedAt, actor, reason string }
	items := []deletion{}
	for rows.Next() {
		var item deletion
		if err = rows.Scan(&item.id, &item.deletedAt, &item.actor, &item.reason); err != nil {
			rows.Close()
			return err
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, item := range items {
		result, execErr := dst.Exec(ctx, `UPDATE contest.contests
SET data=data||jsonb_build_object('deletedBy',$2::text,'deletedReason',$3)
WHERE id=$1 AND data->>'deletedAt'=$4`, item.id, item.actor, item.reason, item.deletedAt)
		if execErr != nil {
			return fmt.Errorf("project legacy contest deletion metadata: %w", execErr)
		}
		if result.RowsAffected() != 1 {
			return fmt.Errorf("legacy contest deletion metadata no longer matches contest %s", item.id)
		}
	}
	return nil
}

func copyTeamsAndHomepage(ctx context.Context, src, dst pgx.Tx, res *report) error {
	rows, err := src.Query(ctx, `SELECT parent_id,id,data,deleted_at,updated_at FROM domain.domains`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var parent, id string
		var data any
		var deleted *time.Time
		var updated time.Time
		if err = rows.Scan(&parent, &id, &data, &deleted, &updated); err != nil {
			return err
		}
		if id == rootID {
			raw := homepageJSON(data)
			if _, err = dst.Exec(ctx, `INSERT INTO site.homepage(singleton,data,updated_at) VALUES(true,$1,$2)`, raw, updated); err != nil {
				return err
			}
			continue
		}
		if err = insert(ctx, dst, "team.teams", map[string]any{"parent_id": parent, "id": id, "data": transformJSON(data, "", false), "deleted_at": deleted, "updated_at": updated}); err != nil {
			return err
		}
	}
	return rows.Err()
}

func copyACL(ctx context.Context, src, dst pgx.Tx, source, target string) error {
	rows, err := src.Query(ctx, `SELECT * FROM `+ident(source).Sanitize())
	if err != nil {
		return err
	}
	defer rows.Close()
	fd := rows.FieldDescriptions()
	idx := map[string]int{}
	for i, f := range fd {
		idx[f.Name] = i
	}
	for rows.Next() {
		v, e := rows.Values()
		if e != nil {
			return e
		}
		data := map[string]any{}
		for k, i := range idx {
			data[k] = v[i]
		}
		roles := data["domain_roles"]
		if id, ok := data["domain_id"].(string); ok {
			if id == rootID {
				data["team_id"] = nil
				data["sitewide"] = true
			} else {
				data["team_id"] = id
				data["sitewide"] = false
			}
		}
		if roles != nil {
			data["team_roles"] = roles
		}
		delete(data, "domain_id")
		delete(data, "domain_roles")
		if e = insert(ctx, dst, target, data); e != nil {
			return fmt.Errorf("copy %s row: %w", source, e)
		}
	}
	return rows.Err()
}

func copyProjected(ctx context.Context, src, dst pgx.Tx, source, target string, override map[string]any) error {
	rows, err := src.Query(ctx, `SELECT * FROM `+ident(source).Sanitize())
	if err != nil {
		return err
	}
	defer rows.Close()
	fd := rows.FieldDescriptions()
	columns, defaults, err := targetColumns(ctx, dst, target)
	if err != nil {
		return err
	}
	sourceIdx := map[string]int{}
	for i, f := range fd {
		sourceIdx[f.Name] = i
	}
	copyCols := make([]string, 0, len(columns))
	for _, col := range columns {
		_, fromSource := sourceIdx[col]
		_, fromOverride := override[col]
		if fromSource || fromOverride {
			copyCols = append(copyCols, col)
		} else if !defaults[col] {
			return fmt.Errorf("%s cannot populate required target column %s", target, col)
		}
	}
	if err := ensureCopyTypes(ctx, dst, target, copyCols); err != nil {
		return err
	}
	chunk := make([][]any, 0, 512)
	flush := func() error {
		if len(chunk) == 0 {
			return nil
		}
		_, e := dst.CopyFrom(ctx, ident(target), copyCols, pgx.CopyFromRows(chunk))
		chunk = chunk[:0]
		return e
	}
	for rows.Next() {
		conn := rows.Conn()
		values, e := scanCopyValues(fd, func(oid uint32) bool { _, ok := conn.TypeMap().TypeForOID(oid); return ok }, rows.Scan, rows.RawValues)
		if e != nil {
			return e
		}
		record := projectCopyRecord(source, copyCols, sourceIdx, values, override)
		row := make([]any, len(copyCols))
		for i, col := range copyCols {
			row[i] = record[col]
		}
		chunk = append(chunk, row)
		if len(chunk) >= cap(chunk) {
			if e = flush(); e != nil {
				return fmt.Errorf("copy %s: %w", target, e)
			}
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if err = flush(); err != nil {
		return fmt.Errorf("copy %s: %w", target, err)
	}
	return nil
}

func scanCopyValues(fields []pgconn.FieldDescription, knownType func(uint32) bool, scan func(...any) error, rawValues func() [][]byte) ([]any, error) {
	values := make([]any, len(fields))
	destinations := make([]any, len(fields))
	jsonValues := make([]json.RawMessage, len(fields))
	scalarValues := make([]any, len(fields))
	unknownText := make([]bool, len(fields))
	for i, field := range fields {
		if field.DataTypeOID == pgtype.JSONOID || field.DataTypeOID == pgtype.JSONBOID {
			destinations[i] = &jsonValues[i]
		} else if !knownType(field.DataTypeOID) {
			if field.Format != pgtype.TextFormatCode {
				return nil, fmt.Errorf("cannot preserve unknown PostgreSQL type OID %d in binary format", field.DataTypeOID)
			}
			unknownText[i] = true
			destinations[i] = nil
		} else {
			destinations[i] = &scalarValues[i]
		}
	}
	if err := scan(destinations...); err != nil {
		return nil, err
	}
	var raw [][]byte
	for _, isUnknown := range unknownText {
		if isUnknown {
			raw = rawValues()
			break
		}
	}
	for i, field := range fields {
		if field.DataTypeOID == pgtype.JSONOID || field.DataTypeOID == pgtype.JSONBOID {
			if jsonValues[i] == nil {
				values[i] = nil
			} else {
				values[i] = json.RawMessage(jsonValues[i])
			}
		} else if unknownText[i] {
			if i >= len(raw) {
				return nil, errors.New("raw PostgreSQL row omitted an unknown text column")
			}
			if raw[i] != nil {
				values[i] = string(raw[i])
			}
		} else {
			values[i] = scalarValues[i]
		}
	}
	return values, nil
}

func ensureCopyTypes(ctx context.Context, tx pgx.Tx, table string, columns []string) error {
	if len(columns) == 0 {
		return nil
	}
	quoted := make([]string, len(columns))
	for i, column := range columns {
		quoted[i] = pgx.Identifier{column}.Sanitize()
	}
	rows, err := tx.Query(ctx, "SELECT "+strings.Join(quoted, ",")+" FROM "+ident(table).Sanitize()+" LIMIT 0")
	if err != nil {
		return err
	}
	fields := rows.FieldDescriptions()
	rows.Close()
	conn := tx.Conn()
	for _, field := range fields {
		if _, ok := conn.TypeMap().TypeForOID(field.DataTypeOID); ok {
			continue
		}
		var typeName string
		if err := tx.QueryRow(ctx, `SELECT format_type($1::oid,NULL)`, field.DataTypeOID).Scan(&typeName); err != nil {
			return fmt.Errorf("resolve target type OID %d: %w", field.DataTypeOID, err)
		}
		loaded, err := conn.LoadType(ctx, typeName)
		if err != nil {
			return fmt.Errorf("load target type %s: %w", typeName, err)
		}
		conn.TypeMap().RegisterType(loaded)
	}
	return nil
}

func projectCopyRecord(source string, copyCols []string, sourceIdx map[string]int, values []any, override map[string]any) map[string]any {
	record := map[string]any{}
	for _, col := range copyCols {
		if i, ok := sourceIdx[col]; ok {
			record[col] = values[i]
		}
	}
	if override != nil {
		for k, v := range override {
			record[k] = v
		}
	}
	auditEvidence := source == "audit.events" || source == "audit.row_history"
	if data, ok := record["data"]; ok && !auditEvidence {
		record["data"] = transformJSON(data, source, true)
	}
	if parent, ok := record["parent_id"].(string); ok && parent == rootID && !auditEvidence {
		record["parent_id"] = ""
	}
	return record
}

func targetColumns(ctx context.Context, tx pgx.Tx, table string) ([]string, map[string]bool, error) {
	rows, err := tx.Query(ctx, `SELECT column_name,is_nullable='YES' OR column_default IS NOT NULL OR is_identity='YES' FROM information_schema.columns WHERE table_schema=$1 AND table_name=$2 ORDER BY ordinal_position`, strings.Split(table, ".")[0], strings.Split(table, ".")[1])
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var cols []string
	defaults := map[string]bool{}
	for rows.Next() {
		var n string
		var d bool
		if err = rows.Scan(&n, &d); err != nil {
			return nil, nil, err
		}
		cols = append(cols, n)
		defaults[n] = d
	}
	return cols, defaults, rows.Err()
}

func insert(ctx context.Context, tx pgx.Tx, table string, record map[string]any) error {
	cols, _, err := targetColumns(ctx, tx, table)
	if err != nil {
		return err
	}
	names := []string{}
	args := []any{}
	place := []string{}
	for _, c := range cols {
		v, ok := record[c]
		if !ok {
			continue
		}
		names = append(names, pgx.Identifier{c}.Sanitize())
		args = append(args, v)
		place = append(place, fmt.Sprintf("$%d", len(args)))
	}
	if len(names) == 0 {
		return fmt.Errorf("no mapped columns for %s", table)
	}
	_, err = tx.Exec(ctx, "INSERT INTO "+ident(table).Sanitize()+"("+strings.Join(names, ",")+") OVERRIDING SYSTEM VALUE VALUES("+strings.Join(place, ",")+")", args...)
	return err
}

func transformJSON(value any, source string, renameDomain bool) any {
	var raw []byte
	switch v := value.(type) {
	case []byte:
		raw = v
	case string:
		raw = []byte(v)
	case json.RawMessage:
		raw = v
	case map[string]any:
		x := transformValue(v, source, renameDomain)
		out, e := json.Marshal(x)
		if e == nil {
			return out
		}
		return value
	default:
		return value
	}
	var x any
	if json.Unmarshal(raw, &x) != nil {
		if _, isText := value.(string); isText {
			encoded, err := json.Marshal(value)
			if err == nil {
				return encoded
			}
		}
		return value
	}
	x = transformValue(x, source, renameDomain)
	out, e := json.Marshal(x)
	if e != nil {
		return value
	}
	return out
}
func transformValue(v any, source string, renameDomain bool) any {
	switch x := v.(type) {
	case []any:
		for i := range x {
			x[i] = transformValue(x[i], source, renameDomain)
		}
		return x
	case map[string]any:
		out := map[string]any{}
		for k, val := range x {
			if renameDomain && k == "domainId" {
				if fmt.Sprint(val) != rootID && val != nil {
					out["teamId"] = val
				}
				continue
			}
			if source == "content.post_revisions" && k == "visibility" {
				continue
			}
			if source == "content.posts" && k == "visibility" && val == "domain" {
				val = "team"
			}
			out[k] = transformValue(val, source, renameDomain)
		}
		return out
	default:
		return v
	}
}
func ident(name string) pgx.Identifier { return pgx.Identifier(strings.Split(name, ".")) }

func hasTable(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, name string) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, name).Scan(&ok)
	return ok, err
}
func copyLatest(ctx context.Context, src, dst pgx.Tx, table string, revision any) error {
	ok, err := hasTable(ctx, src, table)
	if err != nil || !ok {
		return err
	}
	rows, err := src.Query(ctx, `SELECT * FROM `+ident(table).Sanitize()+` ORDER BY revision_no DESC LIMIT 1`)
	if err != nil {
		return err
	}
	defer rows.Close()
	if !rows.Next() {
		return rows.Err()
	}
	v, err := rows.Values()
	if err != nil {
		return err
	}
	fd := rows.FieldDescriptions()
	record := map[string]any{}
	for i, f := range fd {
		record[f.Name] = v[i]
	}
	record["revision_no"] = revision
	target := table
	if table == "storage.file_import_domain_revisions" {
		record["revision_no"] = 1
	}
	return insert(ctx, dst, target, record)
}
func copyCurrentSettings(ctx context.Context, src, dst pgx.Tx) error {
	if err := copyLatest(ctx, src, dst, "auth.login_settings", 1); err != nil {
		return err
	}
	if err := copyLatest(ctx, src, dst, "storage.file_import_domain_revisions", 1); err != nil {
		return err
	}
	return nil
}
func migrateRecaptcha(ctx context.Context, src, dst pgx.Tx) error {
	ok, err := hasTable(ctx, src, "auth.recaptcha_settings")
	if err != nil || !ok {
		return err
	}
	var id string
	var raw []byte
	var actor string
	var reason string
	var created time.Time
	err = src.QueryRow(ctx, `SELECT id,enabled,changed_by,reason,created_at FROM auth.recaptcha_settings ORDER BY revision_no DESC LIMIT 1`).Scan(&id, &raw, &actor, &reason, &created)
	if err == pgx.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	legacy := map[string]bool{}
	_ = json.Unmarshal(raw, &legacy)
	canonical := map[string]bool{}
	for _, op := range api.Catalog() {
		if op.Captcha == nil {
			continue
		}
		if enabled, found := legacy[op.LegacyCaptchaID]; found && op.LegacyCaptchaID != "" {
			canonical[op.OperationID] = enabled
		} else {
			canonical[op.OperationID] = op.Captcha.DefaultEnabled
		}
	}
	encoded, err := json.Marshal(canonical)
	if err != nil {
		return err
	}
	_, err = dst.Exec(ctx, `INSERT INTO auth.recaptcha_settings(revision_no,id,enabled,changed_by,reason,created_at) VALUES(1,$1,$2,$3,$4,$5)`, id, encoded, actor, reason, created)
	return err
}
func backfillPreferences(ctx context.Context, dst pgx.Tx) error {
	_, err := dst.Exec(ctx, `WITH rows AS (SELECT gen_random_uuid() revision_id,id user_id,preferred_locale,default_code_open,created_at FROM auth.users) INSERT INTO auth.preference_revisions(id,user_id,revision_no,data) SELECT revision_id,user_id,1,jsonb_build_object('id',revision_id,'revisionNo',1,'preferences',jsonb_build_object('preferredLocale',preferred_locale,'defaultCodeOpen',default_code_open),'changedBy',user_id,'reason','bootstrap','createdAt',created_at) FROM rows ON CONFLICT(user_id,revision_no) DO NOTHING`)
	return err
}
func migrateRequestEvents(ctx context.Context, src, dst pgx.Tx) error {
	ok, err := hasTable(ctx, src, "audit.events")
	if err != nil || !ok {
		return err
	}
	rows, err := src.Query(ctx, `SELECT id,source,action,actor_id,summary,reason,target_type,target_id,detail,occurred_at FROM audit.events`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var source, action, summary, reason, targetType, targetID string
		var actor *string
		var detail any
		var at time.Time
		if err = rows.Scan(&id, &source, &action, &actor, &summary, &reason, &targetType, &targetID, &detail, &at); err != nil {
			return err
		}
		safe := map[string]any{"legacySource": source, "legacyAction": action, "summary": summary, "reason": reason, "targetType": targetType, "targetId": targetID}
		if raw, ok := detail.([]byte); ok {
			var d map[string]any
			if json.Unmarshal(raw, &d) == nil {
				if ip, ok := d["ip"].(string); ok && net.ParseIP(ip) != nil {
					safe["ip"] = ip
				}
			}
		}
		encoded, _ := json.Marshal(safe)
		opID, eventType := legacyOperation(source, action)
		if _, err = dst.Exec(ctx, `INSERT INTO audit.request_events(id,operation_id,type,detail,actor_id,status_code,occurred_at,request_id) VALUES($1,$2,$3,$4,$5,NULL,$6,NULL)`, id, opID, eventType, encoded, actor, at); err != nil {
			return err
		}
	}
	return rows.Err()
}
func legacyOperation(source, action string) (string, string) {
	switch {
	case source == "auth" && action == "register_success":
		return "create_auth_register", "POST /auth/register"
	case source == "auth" && (action == "login_success" || action == "login_failure"):
		return "create_auth_login", "POST /auth/login"
	case source == "user" && action == "email_change":
		return "update_auth_email", "PATCH /auth/email"
	case source == "user" && action == "password_change":
		return "update_auth_password", "PATCH /auth/password"
	case source == "admin" && action == "login_settings_update":
		return "update_admin_auth_settings", "PATCH /admin/auth/settings"
	default:
		return "legacy_event", "历史记录"
	}
}
func verifyCopiedCounts(ctx context.Context, src, dst pgx.Tx, res *report) error {
	for _, spec := range tablePlan() {
		if _, ok := res.SourceTables[spec.source]; !ok {
			continue
		}
		var n int64
		err := dst.QueryRow(ctx, `SELECT count(*) FROM `+ident(spec.target).Sanitize()).Scan(&n)
		if err != nil {
			return fmt.Errorf("verify %s: %w", spec.target, err)
		}
		res.TargetTables[spec.target] = n
		expected := res.SourceTables[spec.source]
		if spec.source == "domain.domains" {
			var roots int64
			if err = src.QueryRow(ctx, `SELECT count(*) FROM domain.domains WHERE id=$1`, rootID).Scan(&roots); err != nil {
				return err
			}
			expected -= roots
		}
		if spec.source == "domain.global_overrides" {
			var siteRows int64
			if err = src.QueryRow(ctx, `SELECT count(*) FROM domain.domain_overrides WHERE parent_id=$1`, rootID).Scan(&siteRows); err != nil {
				return err
			}
			expected += siteRows
		}
		if spec.source == "domain.domain_overrides" {
			var siteRows int64
			if err = src.QueryRow(ctx, `SELECT count(*) FROM domain.domain_overrides WHERE parent_id=$1`, rootID).Scan(&siteRows); err != nil {
				return err
			}
			expected -= siteRows
		}
		if n != expected {
			return fmt.Errorf("row count mismatch %s -> %s: expected %d, got %d", spec.source, spec.target, expected, n)
		}
	}
	var srcEvents, dstEvents int64
	if _, ok := res.SourceTables["audit.events"]; ok {
		srcEvents = res.SourceTables["audit.events"]
	}
	if err := dst.QueryRow(ctx, `SELECT count(*) FROM audit.request_events`).Scan(&dstEvents); err != nil {
		return err
	}
	if srcEvents != dstEvents {
		return fmt.Errorf("legacy request-event count mismatch: expected %d got %d", srcEvents, dstEvents)
	}
	for _, pair := range []struct{ source, target string }{{"auth.login_settings", "auth.login_settings"}, {"auth.recaptcha_settings", "auth.recaptcha_settings"}, {"storage.file_import_domain_revisions", "storage.file_import_domain_revisions"}} {
		if res.SourceTables[pair.source] == 0 {
			continue
		}
		var n int64
		if err := dst.QueryRow(ctx, `SELECT count(*) FROM `+ident(pair.target).Sanitize()).Scan(&n); err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("current settings invariant failed for %s: expected one row, got %d", pair.target, n)
		}
	}
	var users, prefs int64
	if err := dst.QueryRow(ctx, `SELECT count(*) FROM auth.users`).Scan(&users); err != nil {
		return err
	}
	if err := dst.QueryRow(ctx, `SELECT count(*) FROM auth.preference_revisions`).Scan(&prefs); err != nil {
		return err
	}
	if users != prefs {
		return fmt.Errorf("preference baseline mismatch: %d users, %d snapshots", users, prefs)
	}
	return nil
}

func copyTeamInvitations(ctx context.Context, src, dst pgx.Tx) error {
	rows, err := src.Query(ctx, `SELECT i.id,i.team_id,i.domain_parent,i.created_by,i.revision_no,i.uses,i.created_at,r.enabled,r.max_uses,r.expires_at FROM domain.team_invitations i JOIN domain.team_invitation_revisions r ON r.invitation_id=i.id AND r.revision_no=i.revision_no`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, team, parent, creator string
		var version, uses, maxUses int
		var created, expires time.Time
		var enabled bool
		if err = rows.Scan(&id, &team, &parent, &creator, &version, &uses, &created, &enabled, &maxUses, &expires); err != nil {
			return err
		}
		if parent == rootID {
			parent = ""
		}
		row := map[string]any{"id": id, "team_id": team, "domain_parent": parent, "created_by": creator, "version": version, "enabled": enabled, "max_uses": maxUses, "expires_at": expires, "uses": uses, "created_at": created}
		if err = insert(ctx, dst, "team.invitations", row); err != nil {
			return err
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	var sourceCount, targetCount int64
	if err = src.QueryRow(ctx, `SELECT count(*) FROM domain.team_invitations`).Scan(&sourceCount); err != nil {
		return err
	}
	if err = dst.QueryRow(ctx, `SELECT count(*) FROM team.invitations`).Scan(&targetCount); err != nil {
		return err
	}
	if sourceCount != targetCount {
		return fmt.Errorf("team invitation current-config mismatch: %d legacy invitations, %d current rows", sourceCount, targetCount)
	}
	return nil
}
func copyDriveShares(ctx context.Context, src, dst pgx.Tx) error {
	ok, err := hasTable(ctx, src, "storage.drive_shares")
	if err != nil || !ok {
		return err
	}
	rows, err := src.Query(ctx, `SELECT s.id,s.capability_id,s.drive_id,r.password_hash,r.expires_at,r.revoked_at,s.created_at,r.created_at FROM storage.drive_shares s JOIN storage.drive_share_revisions r ON r.share_id=s.id AND r.revision_no=s.head_revision_no`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, cap, drive string
		var password string
		var expires, revoked *time.Time
		var created, updated time.Time
		if err = rows.Scan(&id, &cap, &drive, &password, &expires, &revoked, &created, &updated); err != nil {
			rows.Close()
			return err
		}
		if err = insert(ctx, dst, "storage.drive_shares", map[string]any{"id": id, "capability_id": cap, "drive_id": drive, "password_hash": password, "expires_at": expires, "revoked_at": revoked, "created_at": created, "updated_at": updated}); err != nil {
			rows.Close()
			return err
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	entries, err := src.Query(ctx, `SELECT s.id,e.ordinal,e.file_id,e.archive_path,e.name,e.size_bytes,e.content_type,e.checksum FROM storage.drive_share_revision_entries e JOIN storage.drive_share_revisions r ON r.id=e.revision_id JOIN storage.drive_shares s ON s.id=r.share_id AND s.head_revision_no=r.revision_no`)
	if err != nil {
		return err
	}
	for entries.Next() {
		var share, file string
		var ordinal int
		var path, name, contentType, checksum string
		var size int64
		if err = entries.Scan(&share, &ordinal, &file, &path, &name, &size, &contentType, &checksum); err != nil {
			entries.Close()
			return err
		}
		if err = insert(ctx, dst, "storage.drive_share_files", map[string]any{"share_id": share, "ordinal": ordinal, "file_id": file, "archive_path": path, "name": name, "size_bytes": size, "content_type": contentType, "checksum": checksum}); err != nil {
			entries.Close()
			return err
		}
	}
	if err = entries.Err(); err != nil {
		entries.Close()
		return err
	}
	entries.Close()
	selections, err := src.Query(ctx, `SELECT s.id,e.ordinal,e.entry_id,e.path,e.name,e.kind,e.file_count FROM storage.drive_share_revision_selections e JOIN storage.drive_share_revisions r ON r.id=e.revision_id JOIN storage.drive_shares s ON s.id=r.share_id AND s.head_revision_no=r.revision_no`)
	if err != nil {
		return err
	}
	for selections.Next() {
		var share, entry, path, name, kind string
		var ordinal, count int
		if err = selections.Scan(&share, &ordinal, &entry, &path, &name, &kind, &count); err != nil {
			selections.Close()
			return err
		}
		if err = insert(ctx, dst, "storage.drive_share_selections", map[string]any{"share_id": share, "ordinal": ordinal, "entry_id": entry, "path": path, "name": name, "kind": kind, "file_count": count}); err != nil {
			selections.Close()
			return err
		}
	}
	if err = selections.Err(); err != nil {
		selections.Close()
		return err
	}
	selections.Close()
	var sourceShares, targetShares int64
	if err = src.QueryRow(ctx, `SELECT count(*) FROM storage.drive_shares`).Scan(&sourceShares); err != nil {
		return err
	}
	if err = dst.QueryRow(ctx, `SELECT count(*) FROM storage.drive_shares`).Scan(&targetShares); err != nil {
		return err
	}
	if sourceShares != targetShares {
		return fmt.Errorf("current drive share configuration mismatch: %d source, %d target; missing current head revision", sourceShares, targetShares)
	}
	return nil
}
func copyPastes(ctx context.Context, src, dst pgx.Tx) error {
	rows, err := src.Query(ctx, `SELECT p.*,r.is_public,COALESCE((SELECT e.reason FROM audit.events e WHERE e.target_type='content.pastes' AND e.target_id=p.id::text ORDER BY e.occurred_at DESC,e.id DESC LIMIT 1),'') AS deleted_reason FROM content.pastes p LEFT JOIN content.paste_revisions r ON r.paste_id=p.id AND r.revision_no=p.revision_no`)
	if err != nil {
		return err
	}
	defer rows.Close()
	fd := rows.FieldDescriptions()
	cols, _, err := targetColumns(ctx, dst, "content.pastes")
	if err != nil {
		return err
	}
	for rows.Next() {
		v, e := rows.Values()
		if e != nil {
			return e
		}
		rec := map[string]any{}
		for i, f := range fd {
			rec[f.Name] = v[i]
		}
		if rec["is_public"] == nil {
			rec["is_public"] = false
		}
		target := map[string]any{}
		for _, c := range cols {
			if value, ok := rec[c]; ok {
				target[c] = value
			}
		}
		if e = insert(ctx, dst, "content.pastes", target); e != nil {
			return e
		}
	}
	return rows.Err()
}
func seedTeamProfiles(ctx context.Context, dst pgx.Tx) error {
	_, err := dst.Exec(ctx, `INSERT INTO team.profile_revisions(id,team_id,revision_no,data,created_by,reason,created_at)
 SELECT gen_random_uuid(),t.id,1,jsonb_strip_nulls(jsonb_build_object('name',t.data->'name','description',t.data->'description','iconUrl',COALESCE(t.data->'iconUrl',t.data->'icon'))),COALESCE(NULLIF(t.data->>'updatedBy','')::uuid,NULLIF(t.data->>'createdBy','')::uuid), 'Initial profile snapshot',t.updated_at
 FROM team.teams t WHERE (t.data ? 'name' OR t.data ? 'description' OR t.data ? 'iconUrl' OR t.data ? 'icon')
 AND COALESCE(NULLIF(t.data->>'updatedBy','')::uuid,NULLIF(t.data->>'createdBy','')::uuid) IS NOT NULL`)
	return err
}
func backfillProblemSections(ctx context.Context, dst pgx.Tx) error {
	raw, err := os.ReadFile("db/migrations/problem-section-revisions.sql")
	if err != nil {
		return err
	}
	marker := "-- Preserve existing independent histories while collapsing composite revisions"
	pieces := strings.SplitN(string(raw), marker, 2)
	if len(pieces) != 2 {
		return errors.New("problem section migration backfill is missing")
	}
	_, err = dst.Exec(ctx, marker+pieces[1])
	return err
}
func backfillContestConfigs(ctx context.Context, dst pgx.Tx) error {
	rows, err := dst.Query(ctx, `SELECT id,data,updated_at FROM contest.contests`)
	if err != nil {
		return err
	}
	type existingContest struct {
		id      string
		raw     []byte
		created time.Time
	}
	items := []existingContest{}
	for rows.Next() {
		var item existingContest
		if err = rows.Scan(&item.id, &item.raw, &item.created); err != nil {
			rows.Close()
			return err
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, item := range items {
		var d map[string]any
		if json.Unmarshal(item.raw, &d) != nil {
			continue
		}
		actor := fmt.Sprint(d["createdBy"])
		if actor == "<nil>" || actor == "" {
			return fmt.Errorf("cannot create contest configuration baseline for %s: missing legacy creator", item.id)
		}
		config := map[string]any{}
		for _, k := range []string{"name", "description", "startsAt", "endsAt", "format", "scoreBasis", "scoreboardVisibility", "ownScoreVisible", "freezeMinutes", "penaltyMinutes", "penaltyMode", "maxSubmissionsPerProblem", "problems"} {
			if v, ok := d[k]; ok {
				config[k] = v
			}
		}
		encoded, _ := json.Marshal(config)
		if _, err = dst.Exec(ctx, `UPDATE contest.contests SET data=jsonb_set(data,'{configVersion}','1'::jsonb,true) WHERE id=$1`, item.id); err != nil {
			return err
		}
		if _, err = dst.Exec(ctx, `INSERT INTO contest.config_revisions(id,contest_id,revision_no,data,actor_id,reason,created_at) VALUES(gen_random_uuid(),$1,1,$2,$3,'initial contest configuration',$4)`, item.id, encoded, actor, item.created); err != nil {
			return err
		}
	}
	return nil
}

var assetPath = regexp.MustCompile(`/assets/([0-9a-fA-F-]{36})`)
var uuidText = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func bindStatementAttachments(ctx context.Context, dst pgx.Tx, res *report) error {
	rows, err := dst.Query(ctx, `SELECT p.id,p.owner_id,p.slug,p.created_at,c.data FROM problem.problems p JOIN problem.content_versions c ON c.problem_id=p.id`)
	if err != nil {
		return err
	}
	type item struct {
		problem, owner string
		created        time.Time
		raw            []byte
	}
	items := []item{}
	for rows.Next() {
		var entry item
		var slug string
		if err = rows.Scan(&entry.problem, &entry.owner, &slug, &entry.created, &entry.raw); err != nil {
			rows.Close()
			return err
		}
		items = append(items, entry)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, entry := range items {
		var value any
		if json.Unmarshal(entry.raw, &value) != nil {
			continue
		}
		ids := map[string]bool{}
		collectStatementAssets(value, ids)
		for fileID := range ids {
			if !uuidText.MatchString(fileID) {
				res.Warnings = append(res.Warnings, fmt.Sprintf("unresolved statement asset reference for problem %s: %s", entry.problem, fileID))
				continue
			}
			var valid bool
			if err = dst.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM storage.files WHERE id=$1 AND category='assets' AND owner_id=$2)`, fileID, entry.owner).Scan(&valid); err != nil {
				return err
			}
			if !valid {
				res.Warnings = append(res.Warnings, fmt.Sprintf("unbound statement asset for problem %s: %s", entry.problem, fileID))
				continue
			}
			if _, err = dst.Exec(ctx, `INSERT INTO storage.problem_statement_attachments(problem_id,file_id,created_by,created_at) VALUES($1,$2,$3,$4) ON CONFLICT(problem_id,file_id) DO NOTHING`, entry.problem, fileID, entry.owner, entry.created); err != nil {
				return err
			}
		}
	}
	return nil
}
func collectStatementAssets(v any, ids map[string]bool) {
	switch x := v.(type) {
	case []any:
		for _, item := range x {
			collectStatementAssets(item, ids)
		}
	case map[string]any:
		for key, value := range x {
			if key == "pdfFileId" {
				if id, ok := value.(string); ok && id != "" {
					ids[id] = true
				}
			}
			if key == "markdown" {
				if markdown, ok := value.(string); ok {
					for _, match := range assetPath.FindAllStringSubmatch(markdown, -1) {
						if len(match) > 1 {
							ids[match[1]] = true
						}
					}
				}
			}
			collectStatementAssets(value, ids)
		}
	}
}

func preflightStatementRefs(ctx context.Context, src pgx.Tx, res *report) error {
	rows, err := src.Query(ctx, `SELECT p.id,p.owner_id,c.data FROM problem.problems p JOIN problem.content_versions c ON c.problem_id=p.id`)
	if err != nil {
		return err
	}
	type refs struct {
		problem, owner string
		raw            []byte
	}
	items := []refs{}
	for rows.Next() {
		var item refs
		if err = rows.Scan(&item.problem, &item.owner, &item.raw); err != nil {
			rows.Close()
			return err
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, item := range items {
		var value any
		if json.Unmarshal(item.raw, &value) != nil {
			continue
		}
		ids := map[string]bool{}
		collectStatementAssets(value, ids)
		for id := range ids {
			if !uuidText.MatchString(id) {
				res.Warnings = append(res.Warnings, fmt.Sprintf("statement file reference unresolved for problem %s: %s", item.problem, id))
				continue
			}
			var valid bool
			if err = src.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM storage.files WHERE id=$1 AND category='assets' AND owner_id=$2)`, id, item.owner).Scan(&valid); err != nil {
				return err
			}
			if !valid {
				res.Warnings = append(res.Warnings, fmt.Sprintf("statement asset will remain unbound for problem %s: %s", item.problem, id))
			}
		}
	}
	return nil
}

func homepageJSON(value any) []byte {
	var raw []byte
	switch v := value.(type) {
	case []byte:
		raw = v
	case string:
		raw = []byte(v)
	case map[string]any:
		b, _ := json.Marshal(v)
		raw = b
	default:
		return []byte(`{"description":"","countdowns":[]}`)
	}
	var data map[string]any
	if json.Unmarshal(raw, &data) != nil {
		return []byte(`{"description":"","countdowns":[]}`)
	}
	projected := map[string]any{"description": data["description"]}
	if projected["description"] == nil {
		projected["description"] = ""
	}
	if countdowns, ok := data["countdowns"]; ok && countdowns != nil {
		projected["countdowns"] = countdowns
	} else {
		projected["countdowns"] = []any{}
	}
	out, err := json.Marshal(projected)
	if err != nil {
		return []byte(`{"description":"","countdowns":[]}`)
	}
	return out
}

func resetSequences(ctx context.Context, tx pgx.Tx) error {
	for _, item := range []struct{ table, column string }{{"auth.captcha_verifications", "id"}, {"audit.row_history", "id"}, {"storage.file_history", "revision"}} {
		query := `SELECT setval(pg_get_serial_sequence($1,$2),GREATEST(COALESCE((SELECT max(` + pgx.Identifier{item.column}.Sanitize() + `) FROM ` + ident(item.table).Sanitize() + `),1),1),(SELECT count(*)>0 FROM ` + ident(item.table).Sanitize() + `))`
		if _, err := tx.Exec(ctx, query, item.table, item.column); err != nil {
			return err
		}
	}
	return nil
}

func preflightRootMappings(ctx context.Context, src pgx.Tx, res *report) error {
	counts := map[string]int64{}
	allowValue := overrideMaskValue("Allow", "allow")
	denyValue := overrideMaskValue("Deny", "deny")
	queries := map[string]string{
		"unmapped active root memberships":            `SELECT count(*) FROM domain.members m JOIN auth.users u ON u.id=m.id::uuid WHERE m.parent_id=$1 AND m.deleted_at IS NULL AND u.is_active AND NOT (m.data#>>'{}' IN ('super_admin','owner') AND u.role='admin')`,
		"root blacklists":                             `SELECT count(*) FROM domain.blacklists WHERE parent_id=$1 AND deleted_at IS NULL`,
		"active root invites":                         `SELECT count(*) FROM domain.invites WHERE parent_id=$1 AND deleted_at IS NULL`,
		"active root join requests":                   `SELECT count(*) FROM domain.join_requests WHERE parent_id=$1 AND deleted_at IS NULL`,
		"unsupported root-local permission overrides": fmt.Sprintf(`SELECT count(*) FROM domain.domain_overrides WHERE parent_id=$1 AND (jsonb_typeof(data)<>'object' OR %s !~ '^[0-9]+$' OR %s !~ '^[0-9]+$' OR (%s & ~%d)<>0 OR (%s & ~%d)<>0)`, overrideText("Allow", "allow"), overrideText("Deny", "deny"), allowValue, supportedOverrideMask, denyValue, supportedOverrideMask),
	}
	var canonical, inactive int64
	if err := src.QueryRow(ctx, `SELECT count(*) FROM domain.members m JOIN auth.users u ON u.id=m.id::uuid WHERE m.parent_id=$1 AND m.deleted_at IS NULL AND u.is_active AND m.data#>>'{}' IN ('super_admin','owner') AND u.role='admin'`, rootID).Scan(&canonical); err != nil {
		return err
	}
	if err := src.QueryRow(ctx, `SELECT count(*) FROM domain.members m LEFT JOIN auth.users u ON u.id=m.id::uuid WHERE m.parent_id=$1 AND m.deleted_at IS NULL AND (u.id IS NULL OR NOT u.is_active)`, rootID).Scan(&inactive); err != nil {
		return err
	}
	if canonical > 0 {
		res.Warnings = append(res.Warnings, fmt.Sprintf("omitted %d root memberships whose effective role is already represented by active platform-admin accounts", canonical))
	}
	if inactive > 0 {
		res.Warnings = append(res.Warnings, fmt.Sprintf("omitted %d inactive or orphaned root memberships; source evidence remains in the backup", inactive))
	}
	for label, q := range queries {
		var n int64
		if err := src.QueryRow(ctx, q, rootID).Scan(&n); err != nil {
			return err
		}
		counts[label] = n
	}
	var affected []string
	for label, n := range counts {
		if n > 0 {
			affected = append(affected, fmt.Sprintf("%s=%d", label, n))
		}
	}
	var rootOverrideCount int64
	if err := src.QueryRow(ctx, `SELECT count(*) FROM domain.domain_overrides WHERE parent_id=$1`, rootID).Scan(&rootOverrideCount); err != nil {
		return err
	}
	if rootOverrideCount > 0 {
		res.Warnings = append(res.Warnings, fmt.Sprintf("projected %d validated root-local permission overrides to auth.user_overrides under parent_id=site; site settings take precedence over global defaults", rootOverrideCount))
	}
	if len(affected) > 0 {
		sort.Strings(affected)
		return fmt.Errorf("legacy root-domain authorization/state has no equivalent team row: %s; conversion is blocked to avoid dropping or changing site permissions", strings.Join(affected, ", "))
	}
	return nil
}

func overrideText(upper, lower string) string {
	return fmt.Sprintf("COALESCE(NULLIF(data->>'%s',''),NULLIF(data->>'%s',''),'0')", upper, lower)
}

func overrideMaskValue(upper, lower string) string {
	value := overrideText(upper, lower)
	return fmt.Sprintf("CASE WHEN %s ~ '^[0-9]+$' AND length(%s)<=18 THEN %s::bigint ELSE -1 END", value, value, value)
}

func copyRootOverrides(ctx context.Context, src, dst pgx.Tx) error {
	rows, err := src.Query(ctx, `SELECT id,data,deleted_at,updated_at FROM domain.domain_overrides WHERE parent_id=$1`, rootID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var data any
		var deleted *time.Time
		var updated time.Time
		if err := rows.Scan(&id, &data, &deleted, &updated); err != nil {
			return err
		}
		if err := insert(ctx, dst, "auth.user_overrides", map[string]any{"parent_id": "site", "id": id, "data": data, "deleted_at": deleted, "updated_at": updated}); err != nil {
			return fmt.Errorf("copy root site override %s: %w", id, err)
		}
	}
	return rows.Err()
}

func copyTeamScoped(ctx context.Context, src, dst pgx.Tx, source, target string) error {
	rows, err := src.Query(ctx, `SELECT parent_id,id,data,deleted_at,updated_at FROM `+ident(source).Sanitize())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var parent, id string
		var data any
		var deleted *time.Time
		var updated time.Time
		if err = rows.Scan(&parent, &id, &data, &deleted, &updated); err != nil {
			return err
		}
		if parent == rootID {
			continue
		}
		if err = insert(ctx, dst, target, map[string]any{"parent_id": parent, "id": id, "data": transformJSON(data, source, true), "deleted_at": deleted, "updated_at": updated}); err != nil {
			return fmt.Errorf("copy %s: %w", source, err)
		}
	}
	return rows.Err()
}
