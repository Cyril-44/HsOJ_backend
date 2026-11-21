package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	contract "hsoj/api"
)

func TestRequestLogFilterRejectsUnknownOperationsAndNormalizesActors(t *testing.T) {
	op, ok := contract.Match(http.MethodPost, "/auth/register")
	if !ok {
		t.Fatal("register route missing from catalog")
	}
	request := httptest.NewRequest(http.MethodGet, "/admin/logs?operationIds=%20"+op.OperationID+"%20&actorIds=00000000-0000-4000-8000-000000000001", nil)
	filter, err := parseRequestLogFilter(request)
	if err != nil || len(filter.OperationIDs) != 1 || filter.OperationIDs[0] != op.OperationID || len(filter.ActorIDs) != 1 {
		t.Fatalf("normalized filter=%#v err=%v", filter, err)
	}
	for _, query := range []string{"operationIds=unknown", "actorIds=bad", "from=bad", "from=2026-02-03T00:00:00Z&to=2026-02-01T00:00:00Z"} {
		if _, err := parseRequestLogFilter(httptest.NewRequest(http.MethodGet, "/admin/logs?"+query, nil)); err == nil {
			t.Fatalf("invalid filter accepted: %s", query)
		}
	}
	if _, err := parseLogFilterOptions(httptest.NewRequest(http.MethodGet, "/admin/operations?groups=account_security", nil), false); err == nil {
		t.Fatal("operation history accepted groups filter")
	}
}
