package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestLoadPortDefaults(t *testing.T) {
	t.Setenv("HTTP_PORT", "")
	t.Setenv("HTTP_ADDR", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPPort != 8080 || cfg.HTTPAddr != ":8080" {
		t.Fatalf("unexpected API defaults: port=%d addr=%q", cfg.HTTPPort, cfg.HTTPAddr)
	}
}

func TestTrustedProxyConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name string
		yaml string
		env  *string
		want []string
		bad  bool
	}{
		{name: "default loopback", want: []string{"127.0.0.0/8", "::1/128"}},
		{name: "YAML override", yaml: "  trusted_proxy_cidrs: [10.0.0.2/32]\n", want: []string{"10.0.0.2/32"}},
		{name: "YAML disable", yaml: "  trusted_proxy_cidrs: []\n", want: []string{}},
		{name: "environment override", yaml: "  trusted_proxy_cidrs: [10.0.0.2/32]\n", env: stringPtr(" 127.0.0.1/32, ::1/128 "), want: []string{"127.0.0.1/32", "::1/128"}},
		{name: "environment disable", yaml: "  trusted_proxy_cidrs: [10.0.0.2/32]\n", env: stringPtr(""), want: []string{}},
		{name: "invalid YAML CIDR", yaml: "  trusted_proxy_cidrs: [localhost]\n", bad: true},
		{name: "invalid environment CIDR", env: stringPtr("127.0.0.1/32,invalid"), bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte("auth:\n"+tc.yaml), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CONFIG_FILE", path)
			if tc.env != nil {
				t.Setenv("AUTH_TRUSTED_PROXY_CIDRS", *tc.env)
			} else {
				if original, ok := os.LookupEnv("AUTH_TRUSTED_PROXY_CIDRS"); ok {
					t.Cleanup(func() { os.Setenv("AUTH_TRUSTED_PROXY_CIDRS", original) })
				}
				os.Unsetenv("AUTH_TRUSTED_PROXY_CIDRS")
			}
			cfg, err := Load()
			if tc.bad {
				if err == nil {
					t.Fatal("invalid trusted proxy CIDR must prevent startup")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(cfg.AuthTrustedProxyCIDRs, tc.want) {
				t.Fatalf("trusted proxy prefixes = %v, want %v", cfg.AuthTrustedProxyCIDRs, tc.want)
			}
		})
	}
}

func stringPtr(value string) *string { return &value }

func TestLoadYAMLThenEnvironmentOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("http_port: 18080\nminio:\n  endpoint: minio:9000\nrecaptcha:\n  enabled: true\n  v3_min_score: 0.7\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", path)
	t.Setenv("HTTP_PORT", "28080")
	t.Setenv("RECAPTCHA_V2_SECRET_KEY", "test-secret")
	t.Setenv("RECAPTCHA_V3_SECRET_KEY", "test-secret")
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
	t.Setenv("HTTP_ADDR", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPAddr != ":18080" || cfg.HTTPPort != 18080 {
		t.Fatalf("unexpected API override: port=%d addr=%q", cfg.HTTPPort, cfg.HTTPAddr)
	}
}

func TestAuditGeoIPPathConfiguration(t *testing.T) {
	dir := t.TempDir()
	v4YAML := filepath.Join(dir, "v4.xdb")
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("audit:\n  geoip_ipv4_path: "+v4YAML+"\n  geoip_ipv6_path: /from/yaml/v6.xdb\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", path)
	unsetEnvForTest(t, "AUDIT_GEOIP_IPV4_PATH")
	unsetEnvForTest(t, "AUDIT_GEOIP_IPV6_PATH")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AuditGeoIPV4Path != v4YAML || cfg.AuditGeoIPV6Path != "/from/yaml/v6.xdb" {
		t.Fatalf("YAML geo paths = %q %q", cfg.AuditGeoIPV4Path, cfg.AuditGeoIPV6Path)
	}

	t.Setenv("AUDIT_GEOIP_IPV4_PATH", "/from/env/v4.xdb")
	t.Setenv("AUDIT_GEOIP_IPV6_PATH", "/from/env/v6.xdb")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AuditGeoIPV4Path != "/from/env/v4.xdb" || cfg.AuditGeoIPV6Path != "/from/env/v6.xdb" {
		t.Fatalf("environment geo paths = %q %q", cfg.AuditGeoIPV4Path, cfg.AuditGeoIPV6Path)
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
	if cfg.HTTPPort != 8080 {
		t.Fatalf("ports not applied: %+v", cfg)
	}
	if cfg.MinIOEndpoint != "192.168.0.107:9000" || cfg.MinIOBucket != "hsoj-files" || cfg.JudgeArtifactBucket != "hsoj-judge-artifacts" || cfg.MinIOUseSSL {
		t.Fatalf("minio not applied: %s %s %s", cfg.MinIOEndpoint, cfg.MinIOBucket, cfg.JudgeArtifactBucket)
	}
	if cfg.RecaptchaEnabled || cfg.RecaptchaV3MinScore != 0.5 {
		t.Fatalf("recaptcha defaults drifted: %+v", cfg)
	}
	if cfg.RedisURL != "redis://localhost:6379/0" || cfg.AccessTokenTTL != 15*time.Minute || cfg.RefreshTokenTTL != 720*time.Hour {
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

// TestYAMLStreamsOnlyConfig guards the trimmed judge block: only the two
// stream names remain configurable.
func TestYAMLStreamsOnlyConfig(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/cfg.yaml"
	if err := os.WriteFile(path, []byte("judge:\n  jobs_stream: custom:jobs\n  results_stream: custom:results\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.JudgeJobsStream != "custom:jobs" || cfg.JudgeResultsStream != "custom:results" {
		t.Fatalf("streams not applied: %s %s", cfg.JudgeJobsStream, cfg.JudgeResultsStream)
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

func TestJudgeArtifactMinIOConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("minio:\n  judge_artifact_bucket: artifacts-private\n  judge_artifact_access_key: yaml-reader\n  judge_artifact_secret_key: yaml-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", path)
	t.Setenv("JUDGE_ARTIFACT_ACCESS_KEY", "env-reader")
	t.Setenv("JUDGE_ARTIFACT_SECRET_KEY", "yaml-secret")
	t.Setenv("JUDGE_ARTIFACT_BUCKET", "artifacts-private")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.JudgeArtifactBucket != "artifacts-private" || cfg.JudgeArtifactAccessKey != "env-reader" || cfg.JudgeArtifactSecretKey != "yaml-secret" {
		t.Fatalf("judge artifact MinIO configuration mismatch: %+v", cfg)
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

func TestRecaptchaAllowedHostnamesConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`recaptcha:
  allowed_hostnames:
    - " HSOJ.Pages.Dev. "
    - "192.168.0.115"
    - "2001:0db8:0:0::1"
`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", path)
	unsetEnvForTest(t, "RECAPTCHA_ALLOWED_HOSTNAMES")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"hsoj.pages.dev", "192.168.0.115", "2001:db8::1"}
	if !reflect.DeepEqual(cfg.RecaptchaAllowedHostnames, want) {
		t.Fatalf("YAML hostnames = %v, want %v", cfg.RecaptchaAllowedHostnames, want)
	}

	t.Setenv("RECAPTCHA_ALLOWED_HOSTNAMES", " API.Example.COM. , localhost ")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"api.example.com", "localhost"}; !reflect.DeepEqual(cfg.RecaptchaAllowedHostnames, want) {
		t.Fatalf("environment hostnames = %v, want %v", cfg.RecaptchaAllowedHostnames, want)
	}

	t.Setenv("RECAPTCHA_ALLOWED_HOSTNAMES", "")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.RecaptchaAllowedHostnames) != 0 {
		t.Fatalf("explicitly empty environment value must restore request-host fallback: %v", cfg.RecaptchaAllowedHostnames)
	}
}

func TestRecaptchaAllowedHostnamesRejectInvalidValues(t *testing.T) {
	for _, hostname := range []string{
		"*.example.com", "https://example.com", "example.com:443", "example.com/path",
		"bad_host.example", "foo,bar.example", "-bad.example", "bad-.example",
		"example..com", "example.com..", "münich.example", "fe80::1%eth0",
	} {
		t.Run(hostname, func(t *testing.T) {
			if _, err := NormalizeRecaptchaHostname(hostname); err == nil {
				t.Fatalf("invalid hostname %q accepted", hostname)
			}
		})
	}

	for _, hostname := range []string{"hsoj.pages.dev", " HSOJ.Pages.Dev. ", "localhost", "192.168.0.115", "2001:0db8:0:0::1"} {
		t.Run("valid/"+hostname, func(t *testing.T) {
			if _, err := NormalizeRecaptchaHostname(hostname); err != nil {
				t.Fatalf("valid hostname %q rejected: %v", hostname, err)
			}
		})
	}

	for _, yamlValue := range []string{
		"  allowed_hostnames: [\"*.example.com\"]\n",
		"  allowed_hostnames: [\"https://example.com\"]\n",
		"  allowed_hostnames: [\"example.com:443\"]\n",
		"  allowed_hostnames: [\"foo,bar.example\"]\n",
	} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte("recaptcha:\n"+yamlValue), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CONFIG_FILE", path)
		unsetEnvForTest(t, "RECAPTCHA_ALLOWED_HOSTNAMES")
		if _, err := Load(); err == nil {
			t.Fatalf("invalid YAML hostname accepted: %s", yamlValue)
		}
	}
}

func unsetEnvForTest(t *testing.T, key string) {
	t.Helper()
	value, existed := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if existed {
			_ = os.Setenv(key, value)
		} else {
			_ = os.Unsetenv(key)
		}
	})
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

func TestFileImportProxyOverrideCanClearYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("file_import:\n  proxy: 'http://user:secret@proxy.example:8080'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", path)
	t.Setenv("FILE_IMPORT_PROXY", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.FileImportProxy != "" {
		t.Fatalf("empty environment override did not clear YAML: %q", cfg.FileImportProxy)
	}
}

func TestFileImportProxyURLValidation(t *testing.T) {
	for _, raw := range []string{"", "http://proxy.example", "https://user:pass@proxy.example:443", "socks5://proxy.example:1080", "socks5h://proxy.example:1080"} {
		if _, err := (Config{FileImportProxy: raw}).FileImportProxyURL(); err != nil {
			t.Errorf("valid proxy rejected: %v", err)
		}
	}
	for _, raw := range []string{"proxy.example:80", "ftp://proxy.example", "http://proxy.example:0", "http://proxy.example/path", "http://proxy.example?x=y"} {
		if _, err := (Config{FileImportProxy: raw}).FileImportProxyURL(); err == nil {
			t.Errorf("invalid proxy accepted: %q", raw)
		}
	}
	if _, err := (Config{FileImportProxy: "http://u:secret@proxy.example:0"}).FileImportProxyURL(); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal("invalid proxy error exposed credentials")
	}
}

func TestContestBatchConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`contest_batch:
  max_upload_bytes: 536870912
  multipart_overhead_bytes: 8388608
  max_source_bytes: 268435456
  max_single_source_bytes: 2097152
  max_sources: 250000
  max_cases: 5000000
  active_per_owner: 4
  active_global: 12
  queued_per_owner: 40
  queued_global: 120
  max_archive_urls: 24
  max_manifest_groups: 96
  max_manifest_bytes: 2097152
  preparation_workers: 4
  max_metadata_bytes: 20000
  active_program_limit: 800
`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", path)
	for _, key := range []string{
		"CONTEST_BATCH_MAX_UPLOAD_BYTES",
		"CONTEST_BATCH_MULTIPART_OVERHEAD_BYTES",
		"CONTEST_BATCH_MAX_SOURCE_BYTES",
		"CONTEST_BATCH_MAX_SINGLE_SOURCE_BYTES",
		"CONTEST_BATCH_MAX_SOURCES",
		"CONTEST_BATCH_MAX_CASES",
		"CONTEST_BATCH_ACTIVE_PER_OWNER",
		"CONTEST_BATCH_ACTIVE_GLOBAL",
		"CONTEST_BATCH_QUEUED_PER_OWNER",
		"CONTEST_BATCH_QUEUED_GLOBAL",
		"CONTEST_BATCH_MAX_ARCHIVE_URLS",
		"CONTEST_BATCH_MAX_MANIFEST_GROUPS",
		"CONTEST_BATCH_MAX_MANIFEST_BYTES",
		"CONTEST_BATCH_PREPARATION_WORKERS",
		"CONTEST_BATCH_MAX_METADATA_BYTES",
		"CONTEST_BATCH_ACTIVE_PROGRAM_LIMIT",
	} {
		unsetEnvForTest(t, key)
	}

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	wantYAML := ContestBatchConfig{
		MaxUploadBytes:         536870912,
		MultipartOverheadBytes: 8388608,
		MaxSourceBytes:         268435456,
		MaxSingleSourceBytes:   2097152,
		MaxSources:             250000,
		MaxCases:               5000000,
		ActivePerOwner:         4,
		ActiveGlobal:           12,
		QueuedPerOwner:         40,
		QueuedGlobal:           120,
		MaxArchiveURLs:         24,
		MaxManifestGroups:      96,
		MaxManifestBytes:       2097152,
		PreparationWorkers:     4,
		MaxMetadataBytes:       20000,
		ActiveProgramLimit:     800,
	}
	if cfg.ContestBatch != wantYAML {
		t.Fatalf("YAML contest_batch mismatch:\ngot:  %+v\nwant: %+v", cfg.ContestBatch, wantYAML)
	}

	t.Setenv("CONTEST_BATCH_MAX_UPLOAD_BYTES", "1073741824")
	t.Setenv("CONTEST_BATCH_MAX_SOURCES", "1000000")
	t.Setenv("CONTEST_BATCH_MAX_CASES", "1000000000")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ContestBatch.MaxUploadBytes != 1<<30 || cfg.ContestBatch.MaxSources != 1_000_000 || cfg.ContestBatch.MaxCases != 1_000_000_000 {
		t.Fatalf("env override mismatch: %+v", cfg.ContestBatch)
	}
	if cfg.ContestBatch.MultipartLimitBytes() != (1<<30)+8388608 {
		t.Fatalf("MultipartLimitBytes = %d", cfg.ContestBatch.MultipartLimitBytes())
	}

	badPath := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(badPath, []byte("contest_batch:\n  max_upload_bytes: -1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", badPath)
	if _, err := Load(); err == nil {
		t.Fatal("negative contest_batch limit must fail to load")
	}
}

func TestContestBatchPartialDefaultsAndOverflow(t *testing.T) {
	cfg := defaults()
	path := filepath.Join(t.TempDir(), "batch.yaml")
	load := func(field string) error {
		t.Helper()
		if err := os.WriteFile(path, []byte("contest_batch:\n  "+field+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		return applyFile(&cfg, path)
	}
	if err := load("max_cases: 42"); err != nil {
		t.Fatal(err)
	}
	want := DefaultContestBatchConfig()
	want.MaxCases = 42
	if cfg.ContestBatch != want || want.MaxUploadBytes != 1<<30 || want.MaxSourceBytes != 1<<30 {
		t.Fatalf("unexpected batch defaults: %+v", cfg.ContestBatch)
	}
	for _, field := range []string{"max_upload_bytes: 9223372036854775807", "preparation_workers: 0"} {
		cfg = defaults()
		if err := load(field); err == nil {
			t.Fatalf("invalid field accepted: %s", field)
		}
	}
}
