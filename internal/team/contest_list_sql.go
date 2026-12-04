package team

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"strings"
)

// Membership and invitations are evaluated in this read, never expanded into grants.
func contestAccessSQL(actorSQL string) string {
	return `WITH authorized AS (
 SELECT c.*, u.role='admin' OR c.data->>'createdBy'=u.id::text AS owner_access,
 COALESCE(acl.view_allow,false) OR COALESCE(acl.edit_allow,false) AND NOT COALESCE(acl.edit_deny,false) OR EXISTS(
 SELECT 1 FROM contest.invitations i JOIN contest.invitation_revisions r ON r.id=i.current_revision_id JOIN contest.invitation_acceptances a ON a.invitation_id=i.id WHERE i.contest_id=c.id AND a.user_id=u.id AND NOT r.disabled AND (r.expires_at IS NULL OR r.expires_at>now())) AS view_allow,
 COALESCE(acl.view_deny,false) AS view_deny
 FROM contest.contests c JOIN auth.users u ON u.id=$1 AND u.is_active
 LEFT JOIN LATERAL (
 SELECT bool_or(e.permission='view' AND e.effect='allow') AS view_allow,
 bool_or(e.permission='view' AND e.effect='deny') AS view_deny,
 bool_or(e.permission='edit' AND e.effect='allow') AS edit_allow,
 bool_or(e.permission='edit' AND e.effect='deny') AS edit_deny
 FROM contest.acl_entries e
 LEFT JOIN team.members m ON m.parent_id=e.team_id AND m.id=u.id::text AND m.deleted_at IS NULL
 WHERE e.revision_id=(c.data->>'aclRevisionId')::uuid AND (e.expires_at IS NULL OR e.expires_at>now())
 AND (e.user_id=u.id OR e.sitewide OR m.id IS NOT NULL AND (cardinality(e.team_roles)=0 OR m.data#>>'{}'=ANY(e.team_roles)) AND NOT EXISTS(SELECT 1 FROM team.blacklists b WHERE b.parent_id=e.team_id AND b.id=u.id::text AND b.deleted_at IS NULL))
 ) acl ON true
 WHERE c.deleted_at IS NULL AND COALESCE(c.data->>'deletedAt','')=''
), visible AS (
 SELECT authorized.*,
   owner_access OR view_allow AND NOT view_deny AS baseline_view
 FROM authorized
 WHERE owner_access OR view_allow AND NOT view_deny OR ` + CatalogViewSQL(actorSQL, PermContestViewAll) + `
)
`
}

func (s *Service) listContestsDatabase(actor uuid.UUID, q ContestListQuery, scope *uuid.UUID) (ContestPage, error) {
	if q.Sort == "" {
		q.Sort = "createdAt"
	}
	if q.Order == "" {
		q.Order = "desc"
	}
	if q.Sort != "createdAt" && q.Sort != "startsAt" || q.Order != "asc" && q.Order != "desc" || len(q.Q) > 256 {
		return ContestPage{}, ErrInvalidInput
	}
	offset, err := parseListCursor(q.Cursor)
	if err != nil {
		return ContestPage{}, err
	}
	if q.Limit <= 0 {
		q.Limit = 20
	}
	q.Limit = min(q.Limit, 100)
	if q.PageSize > 0 {
		q.Page = max(q.Page, 1)
		q.Limit = min(q.PageSize, 100)
		q.PageSize = q.Limit
		if q.Page > 100000000 {
			return ContestPage{}, ErrInvalidInput
		}
		offset = (q.Page - 1) * q.Limit
	}
	args := []any{actor}
	filters := []string{}
	add := func(value any) string { args = append(args, value); return fmt.Sprintf("$%d", len(args)) }
	if q.Q != "" {
		filters = append(filters, "strpos(lower(data->>'name'),lower("+add(q.Q)+"))>0")
	}
	if q.OwnerID != uuid.Nil {
		filters = append(filters, "data->>'createdBy'="+add(q.OwnerID.String()))
	}
	if q.ParticipantID != uuid.Nil {
		filters = append(filters, "visible.baseline_view AND EXISTS(SELECT 1 FROM contest.participants p WHERE p.parent_id=visible.id AND p.id="+add(q.ParticipantID.String())+" AND p.deleted_at IS NULL)")
	}
	if q.ProblemSlug != "" {
		b, _ := json.Marshal([]map[string]string{{"problemSlug": q.ProblemSlug}})
		filters = append(filters, "visible.baseline_view AND data->'problems' @> "+add(string(b))+"::jsonb")
	}
	if scope != nil && *scope != uuid.Nil {
		filters = append(filters, "data->>'teamId'="+add(scope.String()))
	}
	where := ""
	if len(filters) > 0 {
		where = " WHERE " + strings.Join(filters, " AND ")
	}
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return ContestPage{}, err
	}
	defer tx.Rollback()
	out := ContestPage{Page: q.Page, PageSize: q.PageSize, Items: []ContestListItem{}}
	if err = tx.QueryRow(contestAccessSQL("$1")+"SELECT count(*) FROM visible"+where, args...).Scan(&out.Total); err != nil {
		return out, err
	}
	args = append(args, q.Limit, offset)
	rows, err := tx.Query(contestAccessSQL("$1")+`SELECT data,EXISTS(SELECT 1 FROM contest.acl_entries e WHERE e.revision_id=(data->>'aclRevisionId')::uuid AND e.sitewide AND e.effect='allow' AND (e.permission='view' OR e.permission='edit') AND (e.expires_at IS NULL OR e.expires_at>now())) AND NOT EXISTS(SELECT 1 FROM contest.acl_entries e WHERE e.revision_id=(data->>'aclRevisionId')::uuid AND e.sitewide AND e.effect='deny' AND e.permission='view' AND (e.expires_at IS NULL OR e.expires_at>now())),baseline_view FROM visible`+where+" ORDER BY (data->>'"+q.Sort+"')::timestamptz "+q.Order+",id ASC LIMIT "+fmt.Sprintf("$%d OFFSET $%d", len(args)-1, len(args)), args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var b []byte
		var c ContestListItem
		var baselineView bool
		if err = rows.Scan(&b, &c.Sitewide, &baselineView); err != nil {
			return out, err
		}
		if err = json.Unmarshal(b, &c); err != nil {
			return out, err
		}
		if !baselineView {
			c.Problems = []ContestProblem{}
		}
		out.Items = append(out.Items, c)
	}
	if err = rows.Err(); err != nil {
		return out, err
	}
	if offset+len(out.Items) < out.Total {
		out.NextCursor = encodeListCursor(offset + len(out.Items))
	}
	return out, tx.Commit()
}
