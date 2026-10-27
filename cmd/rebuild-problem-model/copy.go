package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func copyCommonTables(ctx context.Context, src, dst pgx.Tx, model *legacyModel, result *report) error {
	// Only history-recording INSERT triggers are paused, inside the destination
	// transaction. All foreign keys and immutable-history guards remain enabled.
	for _, item := range []struct{ table, trigger string }{{"auth.users", "record_account_history"}, {"storage.files", "record_file_history"}, {"storage.drive_nodes", "record_node_history"}} {
		if _, err := dst.Exec(ctx, `ALTER TABLE `+qualified(item.table).Sanitize()+` DISABLE TRIGGER `+pgx.Identifier{item.trigger}.Sanitize()); err != nil {
			return err
		}
	}
	order := []string{"auth.users", "auth.profile_revisions", "auth.login_settings", "auth.recaptcha_settings", "auth.sessions", "auth.captcha_verifications", "auth.account_history", "domain.domains", "domain.members", "domain.blacklists", "domain.invites", "domain.join_requests", "domain.global_overrides", "domain.domain_overrides", "domain.contests", "domain.participants", "problem.banks", "problem.types", "problem.tags", "storage.files", "storage.drives", "storage.file_versions", "storage.drive_nodes", "storage.file_history", "storage.node_history", "storage.problem_file_revisions", "storage.problem_file_entries", "content.posts", "content.post_revisions", "content.comments", "content.comment_revisions", "content.discussions", "content.discussion_revisions", "content.floors", "content.floor_revisions", "content.operations", "judge.submissions", "judge.revisions", "judge.jobs", "judge.artifacts", "judge.idempotency", "judge.outbox", "judge.sample_results", "translate.tasks", "translate.config", "audit.events", "audit.row_history"}
	for _, table := range order {
		if _, ok := result.SourceTables[table]; !ok {
			continue
		}
		if err := copyTable(ctx, src, dst, table, model); err != nil {
			return fmt.Errorf("copy %s: %w", table, err)
		}
	}
	if err := recordMergedProfiles(ctx, dst, model); err != nil {
		return err
	}
	for _, item := range []struct{ table, trigger string }{{"auth.users", "record_account_history"}, {"storage.files", "record_file_history"}, {"storage.drive_nodes", "record_node_history"}} {
		if _, err := dst.Exec(ctx, `ALTER TABLE `+qualified(item.table).Sanitize()+` ENABLE TRIGGER `+pgx.Identifier{item.trigger}.Sanitize()); err != nil {
			return err
		}
	}
	// Imported identities must continue after the largest retained history ID.
	for _, table := range []string{"audit.row_history", "auth.account_history", "auth.captcha_verifications", "storage.file_history", "storage.node_history"} {
		column := "id"
		if table == "auth.account_history" || table == "storage.file_history" || table == "storage.node_history" {
			column = "revision"
		}
		if _, err := dst.Exec(ctx, `SELECT setval(pg_get_serial_sequence($1,$2),GREATEST(COALESCE((SELECT max(`+pgx.Identifier{column}.Sanitize()+`) FROM `+qualified(table).Sanitize()+`),0),1),(SELECT count(*)>0 FROM `+qualified(table).Sanitize()+`))`, table, column); err != nil {
			return err
		}
	}
	return nil
}

func copyTable(ctx context.Context, src, dst pgx.Tx, table string, model *legacyModel) error {
	rows, err := src.Query(ctx, `SELECT * FROM `+qualified(table).Sanitize())
	if err != nil {
		return err
	}
	defer rows.Close()
	fields := rows.FieldDescriptions()
	columns := make([]string, len(fields))
	for i, f := range fields {
		columns[i] = f.Name
	}
	position := func(name string) int {
		for i, c := range columns {
			if c == name {
				return i
			}
		}
		return -1
	}
	// A bounded chunk keeps the source cursor streaming while PostgreSQL COPY
	// performs the actual writes, including large audit and submission tables.
	chunk := make([][]any, 0, 512)
	flush := func() error {
		if len(chunk) == 0 {
			return nil
		}
		_, err := dst.CopyFrom(ctx, qualified(table), columns, pgx.CopyFromRows(chunk))
		chunk = chunk[:0]
		return err
	}
	for rows.Next() {
		values, err := rows.Values()
		if err != nil {
			return err
		}
		idIndex := position("id")
		var accountID uuid.UUID
		if idIndex >= 0 {
			accountID, _ = uuid.Parse(fmt.Sprint(values[idIndex]))
			if raw, ok := values[idIndex].([16]byte); ok {
				accountID = uuid.UUID(raw)
			}
		}
		if table == "auth.users" {
			i := position("profile")
			profile := sourceJSON(values[i])
			normalizeProfile(profile)
			if personal, ok := model.PersonalProfiles[accountID]; ok {
				if err := mergePersonalProfile(accountID, profile, personal); err != nil {
					return err
				}
			}
			values[i] = profile
		}
		if table == "auth.profile_revisions" || table == "auth.account_history" {
			i := position("data")
			values[i] = normalizeProfile(values[i])
		}
		if strings.HasPrefix(table, "content.") || table == "domain.contests" {
			if i := position("data"); i >= 0 {
				values[i] = removePersonalDomain(values[i], model)
			}
			if table == "domain.contests" {
				i := position("parent_id")
				if id, err := uuid.Parse(fmt.Sprint(values[i])); err == nil && domainIsPersonal(id, model) {
					values[i] = uuid.Nil.String()
				}
			}
		}
		if table == "domain.global_overrides" || table == "domain.domain_overrides" {
			i := position("data")
			value := sourceJSON(values[i])
			for _, name := range []string{"allow", "deny", "Allow", "Deny"} {
				if n, ok := value[name].(float64); ok {
					value[name] = uint64(n) &^ uint64(7)
				}
			}
			values[i] = value
		}
		if table == "storage.problem_file_revisions" {
			i := position("actor_id")
			id, _ := uuid.Parse(fmt.Sprint(values[i]))
			if raw, ok := values[i].([16]byte); ok {
				id = uuid.UUID(raw)
			}
			values[i] = model.actor(id)
		}
		if table == "audit.row_history" {
			// Source row snapshots remain evidence. Restores use converted resource histories.
			restorable := false
			if position("restorable") < 0 {
				columns = append(columns, "restorable")
			}
			if len(values) < len(columns) {
				values = append(values, restorable)
			} else if !restorable {
				values[position("restorable")] = false
			}
		}
		// Values decodes jsonb scalars to Go strings/bools/numbers. COPY treats
		// a Go string as already encoded JSON, so a role such as "manager"
		// must be encoded again. Preserve JSON null separately from SQL NULL.
		for i, field := range fields {
			if field.DataTypeOID != pgtype.JSONBOID && field.DataTypeOID != pgtype.JSONOID {
				continue
			}
			if values[i] == nil && rows.RawValues()[i] == nil {
				continue
			}
			encoded, err := json.Marshal(values[i])
			if err != nil {
				return err
			}
			values[i] = encoded
		}
		chunk = append(chunk, values)
		if len(chunk) == cap(chunk) {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return flush()
}

func jsonBytes(value any) []byte {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return raw
}
