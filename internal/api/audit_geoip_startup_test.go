package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hsoj/internal/platform/config"
)

func TestServerStartupRejectsInvalidAuditGeoIPFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "invalid.xdb")
	if err := os.WriteFile(path, []byte("not an xdb"), 0600); err != nil {
		t.Fatal(err)
	}
	server, err := newServer(config.Config{
		AccessTokenTTL:   time.Minute,
		RefreshTokenTTL:  time.Hour,
		JWTAccessSecret:  "a",
		JWTRefreshSecret: "r",
		AuditGeoIPV4Path: path,
	})
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("startup error = %v", err)
	}
	if server != nil {
		server.Close()
	}
}
