package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
)

func TestSQLFileImportDomains(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "import-domain-a", JWTRefreshSecret: "import-domain-r"})
	closeFixture(t, s)
	adminID, token := fixUser(t, s, uuid.NewString()+"@example.test")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	_, ordinaryToken := fixUser(t, s, uuid.NewString()+"@example.test")
	if response := doJSON(t, s, http.MethodGet, "/files/import/domains", ordinaryToken, ""); response.Code != http.StatusOK {
		t.Fatalf("bearer read: %d %s", response.Code, response.Body.String())
	}
	if response := doJSON(t, s, http.MethodGet, "/files/import/domains", "", ""); response.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous read: %d", response.Code)
	}
	current, err := s.latestImportDomainRevision(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	request := func(method, path, body, key string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, req)
		return rec
	}
	base := current.RevisionNo
	response := request(http.MethodPut, "/admin/file-import-domains", fmt.Sprintf(`{"domains":["B.example.org","b.example.org"],"baseRevisionNo":%d,"reason":"update policy"}`, base), uuid.NewString())
	if response.Code != http.StatusOK {
		t.Fatalf("write: %d %s", response.Code, response.Body.String())
	}
	var envelope struct {
		Data importDomainRevision `json:"data"`
	}
	if err = json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Data.RevisionNo != base+1 || len(envelope.Data.Domains) != 1 || envelope.Data.Domains[0] != "b.example.org" || envelope.Data.ChangedBy != adminID {
		t.Fatalf("write response: %+v", envelope.Data)
	}
	if envelope.Data.CreatedAt.IsZero() {
		t.Fatal("write did not return committed createdAt")
	}
	if nullResponse := request(http.MethodPut, "/admin/file-import-domains", fmt.Sprintf(`{"baseRevisionNo":%d,"reason":"clear by mistake"}`, base+1), uuid.NewString()); nullResponse.Code != http.StatusBadRequest {
		t.Fatalf("missing domains: %d %s", nullResponse.Code, nullResponse.Body.String())
	}
	if stale := request(http.MethodPut, "/admin/file-import-domains", fmt.Sprintf(`{"domains":[],"baseRevisionNo":%d,"reason":"stale"}`, base), uuid.NewString()); stale.Code != http.StatusConflict {
		t.Fatalf("stale write: %d %s", stale.Code, stale.Body.String())
	}
	restored := request(http.MethodPost, fmt.Sprintf("/admin/file-import-domains/revisions/%d/restore", base), fmt.Sprintf(`{"baseRevisionNo":%d,"reason":"restore baseline"}`, base+1), uuid.NewString())
	if restored.Code != http.StatusOK {
		t.Fatalf("restore: %d %s", restored.Code, restored.Body.String())
	}
	after, err := s.latestImportDomainRevision(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if after.RevisionNo != base+2 || !equalStrings(after.Domains, current.Domains) {
		t.Fatalf("restored history: %+v, baseline %+v", after, current)
	}
	var auditCount int
	if err = s.stateStore.DB.QueryRow(`SELECT count(*) FROM audit.events WHERE actor_id=$1 AND target_type='file_import_domains' AND action IN ('file_import_domains_update','file_import_domains_restore')`, adminID).Scan(&auditCount); err != nil || auditCount < 2 {
		t.Fatalf("audit count=%d err=%v", auditCount, err)
	}
	for i := 1; i <= 21; i++ {
		if _, err = s.stateStore.DB.Exec(`INSERT INTO storage.file_import_domain_revisions(revision_no,domains,changed_by,reason) VALUES($1,ARRAY[]::text[],$2,'pagination fixture')`, base+2+i, adminID); err != nil {
			t.Fatal(err)
		}
	}
	page := request(http.MethodGet, "/admin/file-import-domains/revisions", "", uuid.NewString())
	if page.Code != http.StatusOK {
		t.Fatalf("history page: %d %s", page.Code, page.Body.String())
	}
	var pageEnvelope struct {
		Data struct {
			Items      []importDomainRevision `json:"items"`
			NextBefore *int                   `json:"nextBefore"`
		} `json:"data"`
	}
	if err = json.Unmarshal(page.Body.Bytes(), &pageEnvelope); err != nil {
		t.Fatal(err)
	}
	if len(pageEnvelope.Data.Items) != 20 || pageEnvelope.Data.NextBefore == nil || *pageEnvelope.Data.NextBefore != pageEnvelope.Data.Items[19].RevisionNo {
		t.Fatalf("history page size/cursor: items=%d cursor=%v", len(pageEnvelope.Data.Items), pageEnvelope.Data.NextBefore)
	}
}
