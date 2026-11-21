package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
)

func TestSQLFileImportDomains(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("run with the isolated LIVE_DATABASE_URL fixture")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "import-domain-a", JWTRefreshSecret: "import-domain-r"})
	closeFixture(t, s)
	if _, err := s.stateStore.DB.ExecContext(t.Context(), `DELETE FROM storage.file_import_domain_revisions`); err != nil {
		t.Fatal(err)
	}
	const initializerCount = 8
	initializerErrors := make(chan error, initializerCount)
	var initializerWait sync.WaitGroup
	for i := 0; i < initializerCount; i++ {
		initializerWait.Add(1)
		go func() {
			defer initializerWait.Done()
			initializerErrors <- ensureDefaultImportDomains(t.Context(), s.stateStore.DB)
		}()
	}
	initializerWait.Wait()
	close(initializerErrors)
	for err := range initializerErrors {
		if err != nil {
			t.Fatal(err)
		}
	}
	adminID, token := fixUser(t, s, uuid.NewString()+"@example.test")
	if err := s.auth.SetRole(adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	_, ordinaryToken := fixUser(t, s, uuid.NewString()+"@example.test")
	if response := doJSON(t, s, http.MethodGet, "/personal/files/import/domains", ordinaryToken, ""); response.Code != http.StatusOK {
		t.Fatalf("bearer read: %d %s", response.Code, response.Body.String())
	}
	if response := doJSON(t, s, http.MethodGet, "/personal/files/import/domains", "", ""); response.Code != http.StatusUnauthorized {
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
	after, err := s.latestImportDomainRevision(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if after.RevisionNo != base+1 || !equalStrings(after.Domains, []string{"b.example.org"}) {
		t.Fatalf("current settings row: %+v", after)
	}
	var rowCount int
	if err = s.stateStore.DB.QueryRow(`SELECT count(*) FROM storage.file_import_domain_revisions`).Scan(&rowCount); err != nil || rowCount != 1 {
		t.Fatalf("settings table retained %d rows: %v", rowCount, err)
	}
}
