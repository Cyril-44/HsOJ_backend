package audit

import (
	"encoding/json"
	"slices"
	"time"
)

// Actions are qualified as source:action so selecting a child never enables
// the same action code in a different category. Sources select all children.
// Groups are broad, curated cross-source categories and are unioned with the
// raw source/action selections.
type Filter struct {
	Sources  []string
	Actions  []string
	Groups   []string
	ActorIDs []string
	From     *time.Time
	To       *time.Time
}
type ActionOption struct {
	Source string `json:"source"`
	Action string `json:"action"`
}

const (
	GroupAccountSecurity = "account_security"
	GroupDriveOperations = "drive_operations"
)

var Groups = []string{GroupAccountSecurity, GroupDriveOperations}

// MatchesGroup uses a literal prefix comparison: an unescaped SQL LIKE
// `drive_%` would also match drivex... because _ is a wildcard.
func MatchesGroup(source, action, group string) bool {
	switch group {
	case GroupAccountSecurity:
		return source == SourceAuth ||
			(source == SourceUser && !hasDrivePrefix(action))
	case GroupDriveOperations:
		return source == SourceUser && hasDrivePrefix(action)
	default:
		return false
	}
}

func hasDrivePrefix(action string) bool {
	const prefix = "drive_"
	return len(action) >= len(prefix) && action[:len(prefix)] == prefix
}

func (f Filter) Matches(source, action, actor string, at time.Time) bool {
	selected := (len(f.Sources) == 0 && len(f.Actions) == 0 && len(f.Groups) == 0) ||
		slices.Contains(f.Sources, source) || slices.Contains(f.Actions, source+":"+action) ||
		slices.ContainsFunc(f.Groups, func(group string) bool {
			return MatchesGroup(source, action, group)
		})
	return selected &&
		(len(f.ActorIDs) == 0 || slices.Contains(f.ActorIDs, actor)) &&
		(f.From == nil || !at.Before(*f.From)) &&
		(f.To == nil || at.Before(*f.To))
}
func jsonList(items []string) string {
	if items == nil {
		items = []string{}
	}
	b, _ := json.Marshal(items)
	return string(b)
}
func (f Filter) Args() []any {
	return []any{jsonList(f.Sources), jsonList(f.Actions), jsonList(f.ActorIDs), f.From, f.To, jsonList(f.Groups)}
}

// SQLPredicate uses six parameters, matching Args. The caller supplies a
// source expression; all values from the HTTP request stay in parameters.
func (f Filter) SQLPredicate(source string) string {
	return `(($1::jsonb='[]' AND $2::jsonb='[]' AND $6::jsonb='[]') OR ` +
		source + ` IN (SELECT jsonb_array_elements_text($1::jsonb)) OR ` +
		source + `||':'||action IN (SELECT jsonb_array_elements_text($2::jsonb)) OR ` +
		`EXISTS (SELECT 1 FROM jsonb_array_elements_text($6::jsonb) AS selected(group_name)
			WHERE (group_name='account_security' AND (` + source + `='auth' OR (` + source + `='user' AND left(action,6)<>'drive_')))
			   OR (group_name='drive_operations' AND ` + source + `='user' AND left(action,6)='drive_'))) ` +
		`AND ($3::jsonb='[]' OR actor_id::text IN (SELECT jsonb_array_elements_text($3::jsonb))) ` +
		`AND ($4::timestamptz IS NULL OR occurred_at >= $4) ` +
		`AND ($5::timestamptz IS NULL OR occurred_at < $5)`
}
