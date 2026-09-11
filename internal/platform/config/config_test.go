package config

import (
	"os"
	"path/filepath"
	"testing"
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
