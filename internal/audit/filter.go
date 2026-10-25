package audit

import (
	"encoding/json"
	"slices"
	"time"
)

// Actions are qualified as source:action so selecting a child never enables
// the same action code in a different category. Sources select all children.
type Filter struct {
	Sources  []string
	Actions  []string
	ActorIDs []string
	From     *time.Time
	To       *time.Time
}
type ActionOption struct {
	Source string `json:"source"`
	Action string `json:"action"`
}

func (f Filter) Matches(source, action, actor string, at time.Time) bool {
	return (len(f.Sources)+len(f.Actions) == 0 || slices.Contains(f.Sources, source) || slices.Contains(f.Actions, source+":"+action)) &&
		(len(f.ActorIDs) == 0 || slices.Contains(f.ActorIDs, actor)) && (f.From == nil || !at.Before(*f.From)) && (f.To == nil || at.Before(*f.To))
}
func jsonList(items []string) string {
	if items == nil {
		items = []string{}
	}
	b, _ := json.Marshal(items)
	return string(b)
}
func (f Filter) Args() []any {
	return []any{jsonList(f.Sources), jsonList(f.Actions), jsonList(f.ActorIDs), f.From, f.To}
}

// SQLPredicate uses five parameters, matching Args. The caller supplies a
// source expression; all values from the HTTP request stay in parameters.
func (f Filter) SQLPredicate(source string) string {
	return `(($1::jsonb='[]' AND $2::jsonb='[]') OR ` + source + ` IN (SELECT jsonb_array_elements_text($1::jsonb)) OR ` + source + `||':'||action IN (SELECT jsonb_array_elements_text($2::jsonb)))
 AND ($3::jsonb='[]' OR actor_id::text IN (SELECT jsonb_array_elements_text($3::jsonb)))
 AND ($4::timestamptz IS NULL OR occurred_at >= $4) AND ($5::timestamptz IS NULL OR occurred_at < $5)`
}
