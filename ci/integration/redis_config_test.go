package integration

import (
	"strings"
	"testing"

	"hsoj/internal/platform/redisconn"
)

func TestRedisCredentialsTLSAndRedactedErrors(t *testing.T) {
	for _, tc := range []struct {
		url, user, password string
		tls                 bool
	}{
		{"localhost:6379", "", "", false},
		{"redis://hsoj-api:p%40ss%3Aword@localhost:6379/0", "hsoj-api", "p@ss:word", false},
		{"rediss://hsoj-api:test-secret@localhost:6379/0", "hsoj-api", "test-secret", true},
	} {
		client, err := redisconn.New(tc.url)
		if err != nil {
			t.Fatal(err)
		}
		options := client.Options()
		if options.Username != tc.user || options.Password != tc.password || (options.TLSConfig != nil) != tc.tls || !options.ContextTimeoutEnabled {
			t.Fatal("Redis authentication/TLS/context settings were not preserved")
		}
		if options.TLSConfig != nil && options.TLSConfig.InsecureSkipVerify {
			t.Fatal("TLS certificate verification disabled")
		}
		client.Close()
	}
	for _, address := range []string{"redis://user:private-secret@localhost:bad/0", "https://user:private-secret@localhost:6379", "localhost", "unix:///tmp/redis.sock"} {
		client, err := redisconn.New(address)
		if client != nil || err == nil || strings.Contains(err.Error(), "private-secret") || strings.Contains(err.Error(), address) {
			t.Fatal("invalid Redis address accepted or echoed")
		}
	}
	if client, err := redisconn.New(""); client != nil || err != nil {
		t.Fatal("optional Redis connection no longer supported")
	}
}
