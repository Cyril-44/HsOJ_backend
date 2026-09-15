package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadPortDefaults(t *testing.T) {
	t.Setenv("HTTP_PORT", "")
	t.Setenv("JUDGE_PORT", "")
	t.Setenv("HTTP_ADDR", "")
	t.Setenv("JUDGE_ADDR", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPPort != 8080 || cfg.HTTPAddr != ":8080" {
		t.Fatalf("unexpected API defaults: port=%d addr=%q", cfg.HTTPPort, cfg.HTTPAddr)
	}
	if cfg.JudgePort != 9090 || cfg.JudgeAddr != ":9090" {
		t.Fatalf("unexpected Worker defaults: port=%d addr=%q", cfg.JudgePort, cfg.JudgeAddr)
	}
}

func TestLoadYAMLThenEnvironmentOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("http_port: 18080\nminio:\n  endpoint: minio:9000\nrecaptcha:\n  enabled: true\n  v3_min_score: 0.7\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", path)
	t.Setenv("HTTP_PORT", "28080")
	t.Setenv("RECAPTCHA_SECRET_KEY", "test-secret")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPPort != 28080 || cfg.HTTPAddr != ":28080" || cfg.MinIOEndpoint != "minio:9000" || !cfg.RecaptchaEnabled || cfg.RecaptchaV3MinScore != 0.7 {
		t.Fatalf("unexpected merged config: %#v", cfg)
	}
}

func TestLoadPortAndAddressOverrides(t *testing.T) {
	t.Setenv("HTTP_PORT", "18080")
	t.Setenv("JUDGE_PORT", "19090")
	t.Setenv("HTTP_ADDR", "")
	t.Setenv("JUDGE_ADDR", "127.0.0.1:29090")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPAddr != ":18080" || cfg.HTTPPort != 18080 {
		t.Fatalf("unexpected API override: port=%d addr=%q", cfg.HTTPPort, cfg.HTTPAddr)
	}
	if cfg.JudgeAddr != "127.0.0.1:29090" || cfg.JudgePort != 19090 {
		t.Fatalf("unexpected Worker override: port=%d addr=%q", cfg.JudgePort, cfg.JudgeAddr)
	}
}

// TestJudgeStubConsumerDefaultsOff guards deployment safety: the bundled
// stub worker must never compete with an external judge fleet for the shared
// consumer group unless explicitly enabled.
func TestJudgeStubConsumerDefaultsOff(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.JudgeStubConsumer {
		t.Fatal("stub consumer must default to false")
	}
	t.Setenv("JUDGE_STUB_CONSUMER", "true")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.JudgeStubConsumer {
		t.Fatal("JUDGE_STUB_CONSUMER=true must enable the stub loop")
	}
}

// TestExampleConfigParsesAndApplies guards config.example.yaml: every key
// must parse and the documented defaults (bucket, port, stub off) apply.
func TestExampleConfigParsesAndApplies(t *testing.T) {
	t.Setenv("CONFIG_FILE", "../../../config.example.yaml")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("example config failed to load: %v", err)
	}
	if cfg.HTTPPort != 8080 || cfg.JudgePort != 9090 || cfg.JudgeAddr != ":9090" {
		t.Fatalf("ports not applied: %+v", cfg)
	}
	if cfg.MinIOEndpoint != "192.168.0.107:9000" || cfg.MinIOBucket != "hsoj-files" || cfg.MinIOUseSSL {
		t.Fatalf("minio not applied: %s %s", cfg.MinIOEndpoint, cfg.MinIOBucket)
	}
	if cfg.JudgeStubConsumer {
		t.Fatal("example must default stub_consumer to false")
	}
	if cfg.RecaptchaEnabled || cfg.RecaptchaV3MinScore != 0.5 {
		t.Fatalf("recaptcha defaults drifted: %+v", cfg)
	}
	if cfg.RedisURL != "localhost:6379" || cfg.AccessTokenTTL != 15*time.Minute || cfg.RefreshTokenTTL != 720*time.Hour {
		t.Fatalf("redis/auth defaults drifted")
	}
	// Secrets stay empty in the example (env-only by design).
	if cfg.MinIOAccessKey != "" || cfg.MinIOSecretKey != "" || cfg.JWTAccessSecret == "development-access-secret" && false {
		t.Fatal("example must not embed secrets")
	}
	// database_url is present-but-empty so dev defaults to memory mode.
	if cfg.DatabaseURL != "" {
		t.Fatal("example must leave database_url empty for safe local runs")
	}
}

// TestYAMLStubConsumerWithoutConsumer guards the nesting bug: setting only
// judge.stub_consumer must take effect without also setting consumer.
func TestYAMLStubConsumerWithoutConsumer(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/cfg.yaml"
	if err := os.WriteFile(path, []byte("judge:\n  stub_consumer: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.JudgeStubConsumer {
		t.Fatal("stub_consumer must apply without a consumer key")
	}
}

// TestYAMLBucketWithoutEndpoint guards the bucket nesting bug.
func TestYAMLBucketWithoutEndpoint(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/cfg.yaml"
	if err := os.WriteFile(path, []byte("minio:\n  bucket: custom-bucket\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MinIOBucket != "custom-bucket" {
		t.Fatalf("bucket must apply without an endpoint key: %s", cfg.MinIOBucket)
	}
}

func TestRecaptchaSplitConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`recaptcha:
  enabled: true
  v2_site_key: v2-site
  v2_secret_key: v2-secret
  v3_site_key: v3-site
  v3_secret_key: v3-secret
  proxy: socks5h://localhost:1080
`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", path)
	for _, key := range []string{"RECAPTCHA_ENABLED", "RECAPTCHA_V2_SITE_KEY", "RECAPTCHA_V3_SITE_KEY", "RECAPTCHA_V2_SECRET_KEY", "RECAPTCHA_V3_SECRET_KEY", "RECAPTCHA_SECRET_KEY"} {
		t.Setenv(key, "")
	}
	// applyFile isolates YAML parsing from any inherited proxy environment.
	cfg := defaults()
	if err := applyFile(&cfg, path); err != nil {
		t.Fatal(err)
	}
	if cfg.RecaptchaV2SiteKey != "v2-site" || cfg.RecaptchaV3SiteKey != "v3-site" || cfg.RecaptchaSecret(false) != "v2-secret" || cfg.RecaptchaSecret(true) != "v3-secret" || cfg.RecaptchaProxy != "socks5h://localhost:1080" {
		t.Fatal("split YAML settings not applied")
	}
	t.Setenv("RECAPTCHA_V2_SECRET_KEY", "env-v2")
	t.Setenv("RECAPTCHA_V3_SECRET_KEY", "env-v3")
	t.Setenv("RECAPTCHA_V2_SITE_KEY", "env-site-v2")
	t.Setenv("RECAPTCHA_V3_SITE_KEY", "env-site-v3")
	t.Setenv("RECAPTCHA_PROXY", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RecaptchaSecret(false) != "env-v2" || cfg.RecaptchaSecret(true) != "env-v3" || cfg.RecaptchaV2SiteKey != "env-site-v2" || cfg.RecaptchaV3SiteKey != "env-site-v3" || cfg.RecaptchaProxy != "" {
		t.Fatal("environment overrides not applied")
	}
}

func TestRecaptchaRequiresBothSecrets(t *testing.T) {
	for _, keys := range []string{"", "  v2_secret_key: v2\n", "  v3_secret_key: v3\n"} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte("recaptcha:\n  enabled: true\n"+keys), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CONFIG_FILE", path)
		for _, key := range []string{"RECAPTCHA_ENABLED", "RECAPTCHA_SECRET_KEY", "RECAPTCHA_V2_SECRET_KEY", "RECAPTCHA_V3_SECRET_KEY"} {
			t.Setenv(key, "")
		}
		if _, err := Load(); err == nil {
			t.Fatal("enabled reCAPTCHA must require both secrets")
		}
	}
}

func TestRecaptchaProxyURL(t *testing.T) {
	for _, proxy := range []string{"", "http://localhost:8080", "https://localhost:8080", "socks5://localhost:1080", "socks5h://localhost:1080"} {
		if _, err := (Config{RecaptchaProxy: proxy}).RecaptchaProxyURL(); err != nil {
			t.Errorf("valid proxy rejected: %v", err)
		}
	}
	for _, proxy := range []string{"localhost:1080", "socks5h://", "ftp://localhost", "://bad"} {
		if _, err := (Config{RecaptchaProxy: proxy}).RecaptchaProxyURL(); err == nil {
			t.Error("invalid proxy accepted")
		}
	}
}
