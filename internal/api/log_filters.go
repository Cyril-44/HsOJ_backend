package api

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	contract "hsoj/api"

	"hsoj/internal/audit"
)

func parseRequestLogFilter(r *http.Request) (audit.RequestFilter, error) {
	q := r.URL.Query()
	f := audit.RequestFilter{}
	for name, dst := range map[string]*[]string{"operationIds": &f.OperationIDs, "actorIds": &f.ActorIDs} {
		seen := map[string]bool{}
		for _, raw := range strings.Split(q.Get(name), ",") {
			value := strings.TrimSpace(raw)
			if value == "" {
				continue
			}
			if len(value) > 256 || len(seen) >= 200 {
				return f, fmt.Errorf("invalid %s filter", name)
			}
			if name == "operationIds" && value != "legacy_event" && !slices.ContainsFunc(contract.Catalog(), func(o contract.Operation) bool { return o.OperationID == value }) {
				return f, fmt.Errorf("unknown operationId")
			}
			if name == "actorIds" {
				id, err := uuid.Parse(value)
				if err != nil {
					return f, fmt.Errorf("invalid actor ID")
				}
				value = id.String()
			}
			if !seen[value] {
				*dst = append(*dst, value)
				seen[value] = true
			}
		}
	}
	for name, dst := range map[string]**time.Time{"from": &f.From, "to": &f.To} {
		if raw := q.Get(name); raw != "" {
			t, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				return f, fmt.Errorf("%s must be RFC3339", name)
			}
			*dst = &t
		}
	}
	if f.From != nil && f.To != nil && !f.From.Before(*f.To) {
		return f, fmt.Errorf("from must precede to")
	}
	return f, nil
}

func parseLogFilter(r *http.Request) (audit.Filter, error) {
	return parseLogFilterOptions(r, true)
}

func parseLogFilterOptions(r *http.Request, allowGroups bool) (audit.Filter, error) {
	f := audit.Filter{}
	q := r.URL.Query()
	if !allowGroups {
		for _, value := range q["groups"] {
			if strings.TrimSpace(value) != "" {
				return audit.Filter{}, fmt.Errorf("groups are not supported for operation history")
			}
		}
	}
	seenGroups := map[string]bool{}
	for _, raw := range q["groups"] {
		for _, value := range strings.Split(raw, ",") {
			value = strings.TrimSpace(value)
			if value == "" {
				continue
			}
			if len(value) > 256 || len(seenGroups) >= 200 {
				return f, fmt.Errorf("invalid groups filter")
			}
			if !slices.Contains(audit.Groups, value) {
				return f, fmt.Errorf("unknown group")
			}
			if !seenGroups[value] {
				f.Groups = append(f.Groups, value)
				seenGroups[value] = true
			}
		}
	}
	for name, dst := range map[string]*[]string{"sources": &f.Sources, "actions": &f.Actions, "actorIds": &f.ActorIDs} {
		seen := map[string]bool{}
		for _, value := range strings.Split(q.Get(name), ",") {
			value = strings.TrimSpace(value)
			if value == "" {
				continue
			}
			if len(value) > 256 || len(seen) >= 200 {
				return f, fmt.Errorf("invalid %s filter", name)
			}
			if name == "sources" && !slices.Contains(audit.Sources, value) {
				return f, fmt.Errorf("unknown source")
			}
			if name == "actions" {
				source, code, ok := strings.Cut(value, ":")
				if !ok || code == "" || !slices.Contains(audit.Sources, source) {
					return f, fmt.Errorf("actions must be source:action")
				}
			}
			if name == "actorIds" {
				id, err := uuid.Parse(value)
				if err != nil {
					return f, fmt.Errorf("invalid actor ID")
				}
				value = id.String()
			}
			if !seen[value] {
				*dst = append(*dst, value)
				seen[value] = true
			}
		}
	}
	for name, dst := range map[string]**time.Time{"from": &f.From, "to": &f.To} {
		if raw := q.Get(name); raw != "" {
			t, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				return f, fmt.Errorf("%s must be RFC3339", name)
			}
			*dst = &t
		}
	}
	if f.From != nil && f.To != nil && !f.From.Before(*f.To) {
		return f, fmt.Errorf("from must precede to")
	}
	return f, nil
}
