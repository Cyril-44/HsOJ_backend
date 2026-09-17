package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"hsoj/internal/platform/config"
)

func TestStartupRejectsConfiguredDependencyFailures(t *testing.T) {
	denied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<Error><Code>AccessDenied</Code><Message>Access Denied.</Message></Error>`))
	}))
	defer denied.Close()
	for _, tc := range []struct {
		name    string
		cfg     config.Config
		message string
	}{
		{"PostgreSQL unavailable", config.Config{DatabaseURL: "postgres://127.0.0.1:1/missing?sslmode=disable&connect_timeout=1"}, "initialize PostgreSQL"},
		{"incomplete MinIO credentials", config.Config{MinIOEndpoint: "localhost:9000"}, "MINIO_SECRET_KEY"},
		{"MinIO denied", config.Config{MinIOEndpoint: strings.TrimPrefix(denied.URL, "http://"), MinIOAccessKey: "test", MinIOSecretKey: "test"}, "minio bucket check"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, err := NewWithError(tc.cfg)
			if server != nil || err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("must fail startup rather than fall back to memory: server=%v error=%v", server != nil, err)
			}
		})
	}
}

func TestStartupAllowsExplicitMemoryMode(t *testing.T) {
	server, err := NewWithError(config.Config{})
	if err != nil || server == nil || server.stateStore != nil {
		t.Fatalf("explicit memory mode: %v", err)
	}
}
