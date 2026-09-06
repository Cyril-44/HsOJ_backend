package config

import "testing"

func TestLoadPortDefaults(t *testing.T) {
	t.Setenv("HTTP_PORT", "")
	t.Setenv("JUDGE_PORT", "")
	t.Setenv("HTTP_ADDR", "")
	t.Setenv("JUDGE_ADDR", "")
	cfg := Load()
	if cfg.HTTPPort != 8080 || cfg.HTTPAddr != ":8080" {
		t.Fatalf("unexpected API defaults: port=%d addr=%q", cfg.HTTPPort, cfg.HTTPAddr)
	}
	if cfg.JudgePort != 9090 || cfg.JudgeAddr != ":9090" {
		t.Fatalf("unexpected Worker defaults: port=%d addr=%q", cfg.JudgePort, cfg.JudgeAddr)
	}
}

func TestLoadPortAndAddressOverrides(t *testing.T) {
	t.Setenv("HTTP_PORT", "18080")
	t.Setenv("JUDGE_PORT", "19090")
	t.Setenv("HTTP_ADDR", "")
	t.Setenv("JUDGE_ADDR", "127.0.0.1:29090")
	cfg := Load()
	if cfg.HTTPAddr != ":18080" || cfg.HTTPPort != 18080 {
		t.Fatalf("unexpected API override: port=%d addr=%q", cfg.HTTPPort, cfg.HTTPAddr)
	}
	if cfg.JudgeAddr != "127.0.0.1:29090" || cfg.JudgePort != 19090 {
		t.Fatalf("unexpected Worker override: port=%d addr=%q", cfg.JudgePort, cfg.JudgeAddr)
	}
}
