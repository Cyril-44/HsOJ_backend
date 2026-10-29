package main

import (
	"context"
	"strings"
	"testing"
)

func TestInstallDoesNotFallBackToAPICredentials(t *testing.T) {
	t.Setenv("MAINTENANCE_DATABASE_URL", "")
	t.Setenv("DATABASE_URL", "postgres://api:credential-must-not-be-used@127.0.0.1/fixture")
	// A broken API config must not be read by the maintenance write path.
	t.Setenv("CONFIG_FILE", "/missing-api-config")
	err := run(context.Background(), false)
	if err == nil || !strings.Contains(err.Error(), "MAINTENANCE_DATABASE_URL") || strings.Contains(err.Error(), "credential-must-not-be-used") {
		t.Fatal("installation should require independent maintenance credentials", err)
	}
}
