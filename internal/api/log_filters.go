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
			if name == "operationIds" && !slices.ContainsFunc(contract.Catalog(), func(o contract.Operation) bool { return o.OperationID == value }) {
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
