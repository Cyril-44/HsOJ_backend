package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	contract "hsoj/api"
)

func TestOperationAuditDefaultsAndCatalogFilters(t *testing.T) {
	defaults := operationDefaults()
	register, ok := contract.Match(http.MethodPost, "/auth/register")
	if !ok || !defaults[register.OperationID] {
		t.Fatal("registration audit should preserve existing auth coverage by default")
	}
	read, ok := contract.Match(http.MethodGet, "/admin/logs")
	if !ok || defaults[read.OperationID] {
		t.Fatal("read-only admin logging should be opt-in by default")
	}
	r := httptest.NewRequest(http.MethodGet, "/admin/logs?operationIds="+register.OperationID+"&actorIds=00000000-0000-4000-8000-000000000001", nil)
	filter, err := parseRequestLogFilter(r)
	if err != nil || len(filter.OperationIDs) != 1 || filter.OperationIDs[0] != register.OperationID || len(filter.ActorIDs) != 1 {
		t.Fatalf("request log filter: %#v err=%v", filter, err)
	}
	invalid := httptest.NewRequest(http.MethodGet, "/admin/logs?operationIds=unknown", nil)
	if _, err := parseRequestLogFilter(invalid); err == nil {
		t.Fatal("unknown operation ID should be rejected")
	}
}

func TestPublicOperationCatalogRoundTripAndStaleness(t *testing.T) {
	want := contract.Catalog()
	encoded, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got []contract.Operation
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	if !samePublicOperationCatalog(got, want) {
		t.Fatal("public catalog must survive its JSON round trip")
	}
	got[0].Path += "/stale"
	if samePublicOperationCatalog(got, want) {
		t.Fatal("changed catalog must be rejected")
	}
}

func TestOperationResponseWriterPreservesOptionalStreamingInterfaces(t *testing.T) {
	underlying := httptest.NewRecorder()
	tracked, wrapped := trackedResponseWriter(underlying)
	if _, ok := wrapped.(http.Flusher); !ok {
		t.Fatal("flusher capability was lost")
	}
	wrapped.WriteHeader(http.StatusBadRequest)
	wrapped.(http.Flusher).Flush()
	if tracked.status != http.StatusBadRequest || underlying.Code != http.StatusBadRequest {
		t.Fatalf("status tracking failed: tracked=%d response=%d", tracked.status, underlying.Code)
	}

	plain := struct{ http.ResponseWriter }{httptest.NewRecorder()}
	_, plainWrapped := trackedResponseWriter(plain)
	if _, ok := plainWrapped.(http.Flusher); ok {
		t.Fatal("wrapper exposed unsupported streaming capability")
	}
}
