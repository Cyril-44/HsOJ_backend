package config

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	AppEnv, HTTPAddr, DatabaseURL, RedisURL                        string
	HTTPPort, JudgePort                                            int
	JudgeAddr                                                      string
	JudgeJobsStream, JudgeResultsStream, JudgeGroup, JudgeConsumer string
	JudgeReclaimAfter                                              time.Duration
	// JudgeStubConsumer enables the bundled stub worker's consume loop.
	// It defaults to false: two worker implementations must never compete
	// inside one consumer group, so the stub only runs when a deployment
	// explicitly opts in (offline development without an external judge).
	JudgeStubConsumer                                          bool
	MinIOEndpoint, MinIOAccessKey, MinIOSecretKey, MinIOBucket string
	MinIOUseSSL                                                bool
	JWTAccessSecret, JWTRefreshSecret                          string
	AccessTokenTTL, RefreshTokenTTL                            time.Duration
	WebSocketAllowedOrigins                                    []string
	RecaptchaEnabled                                           bool
	RecaptchaSiteKey, RecaptchaSecretKey, RecaptchaVerifyURL   string
	RecaptchaV2SiteKey, RecaptchaV2SecretKey                   string
	RecaptchaV3SiteKey, RecaptchaV3SecretKey                   string
	RecaptchaProxy                                             string
	RecaptchaV3MinScore                                        float64
}

// Load applies defaults, optional YAML configuration, then environment
// variables. Environment variables deliberately win so container secret
// injection never requires modifying a mounted config file.
func Load() (Config, error) {
	cfg := defaults()
	if path := env("CONFIG_FILE", "config.yaml"); path != "" {
		if err := applyFile(&cfg, path); err != nil && !(path == "config.yaml" && os.IsNotExist(err)) {
			return Config{}, fmt.Errorf("load config file %q: %w", path, err)
		}
	}
	applyEnv(&cfg)
	if cfg.RecaptchaEnabled && (cfg.RecaptchaSecret(false) == "" || cfg.RecaptchaSecret(true) == "") {
		return Config{}, fmt.Errorf("RECAPTCHA_V2_SECRET_KEY and RECAPTCHA_V3_SECRET_KEY are required when reCAPTCHA is enabled")
	}
	if _, err := cfg.RecaptchaProxyURL(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func defaults() Config {
	return Config{
		HTTPPort: 8080, JudgePort: 9090, RedisURL: "localhost:6379",
		JudgeJobsStream: "oj:judge:jobs", JudgeResultsStream: "oj:judge:results",
		JudgeGroup: "judge-workers", JudgeConsumer: "worker-1", JudgeReclaimAfter: 2 * time.Minute,
		JudgeStubConsumer: false,
		JWTAccessSecret:   "development-access-secret", JWTRefreshSecret: "development-refresh-secret",
		AccessTokenTTL: 15 * time.Minute, RefreshTokenTTL: 30 * 24 * time.Hour,
		WebSocketAllowedOrigins: []string{"http://localhost:5173"},
		RecaptchaVerifyURL:      "https://www.google.com/recaptcha/api/siteverify", RecaptchaV3MinScore: 0.5,
		MinIOBucket: "hsoj-files",
	}
}

type fileConfig struct {
	AppEnv                  string   `yaml:"app_env"`
	HTTPAddr                string   `yaml:"http_addr"`
	HTTPPort                int      `yaml:"http_port"`
	DatabaseURL             string   `yaml:"database_url"`
	RedisURL                string   `yaml:"redis_url"`
	WebSocketAllowedOrigins []string `yaml:"websocket_allowed_origins"`
	Judge                   struct {
		Addr          string `yaml:"addr"`
		JobsStream    string `yaml:"jobs_stream"`
		ResultsStream string `yaml:"results_stream"`
		Group         string `yaml:"group"`
		Consumer      string `yaml:"consumer"`
		Port          int    `yaml:"port"`
		ReclaimAfter  string `yaml:"reclaim_after"`
		StubConsumer  bool   `yaml:"stub_consumer"`
	} `yaml:"judge"`
	MinIO struct {
		Endpoint  string `yaml:"endpoint"`
		AccessKey string `yaml:"access_key"`
		SecretKey string `yaml:"secret_key"`
		Bucket    string `yaml:"bucket"`
		UseSSL    bool   `yaml:"use_ssl"`
	} `yaml:"minio"`
	Auth struct {
		JWTAccessSecret  string `yaml:"jwt_access_secret"`
		JWTRefreshSecret string `yaml:"jwt_refresh_secret"`
		AccessTokenTTL   string `yaml:"access_token_ttl"`
		RefreshTokenTTL  string `yaml:"refresh_token_ttl"`
	} `yaml:"auth"`
	Recaptcha struct {
		Enabled     bool    `yaml:"enabled"`
		V2SiteKey   string  `yaml:"v2_site_key"`
		V2SecretKey string  `yaml:"v2_secret_key"`
		V3SiteKey   string  `yaml:"v3_site_key"`
		V3SecretKey string  `yaml:"v3_secret_key"`
		Proxy       string  `yaml:"proxy"`
		SiteKey     string  `yaml:"site_key"`
		SecretKey   string  `yaml:"secret_key"`
		VerifyURL   string  `yaml:"verify_url"`
		V3MinScore  float64 `yaml:"v3_min_score"`
	} `yaml:"recaptcha"`
}

func applyFile(cfg *Config, path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var f fileConfig
	if err := yaml.Unmarshal(b, &f); err != nil {
		return err
	}
	if f.AppEnv != "" {
		cfg.AppEnv = f.AppEnv
	}
	if f.HTTPPort != 0 {
		cfg.HTTPPort = f.HTTPPort
	}
	if f.HTTPAddr != "" {
		cfg.HTTPAddr = f.HTTPAddr
	}
	if f.DatabaseURL != "" {
		cfg.DatabaseURL = f.DatabaseURL
	}
	if f.RedisURL != "" {
		cfg.RedisURL = f.RedisURL
	}
	if len(f.WebSocketAllowedOrigins) != 0 {
		cfg.WebSocketAllowedOrigins = f.WebSocketAllowedOrigins
	}
	if f.Judge.Port != 0 {
		cfg.JudgePort = f.Judge.Port
	}
	if f.Judge.Addr != "" {
		cfg.JudgeAddr = f.Judge.Addr
	}
	if f.Judge.JobsStream != "" {
		cfg.JudgeJobsStream = f.Judge.JobsStream
	}
	if f.Judge.ResultsStream != "" {
		cfg.JudgeResultsStream = f.Judge.ResultsStream
	}
	if f.Judge.Group != "" {
		cfg.JudgeGroup = f.Judge.Group
	}
	if f.Judge.Consumer != "" {
		cfg.JudgeConsumer = f.Judge.Consumer
	}
	if f.Judge.StubConsumer {
		cfg.JudgeStubConsumer = true
	}
	if f.Judge.ReclaimAfter != "" {
		if d, e := time.ParseDuration(f.Judge.ReclaimAfter); e != nil {
			return fmt.Errorf("judge.reclaim_after: %w", e)
		} else {
			cfg.JudgeReclaimAfter = d
		}
	}
	if f.MinIO.Endpoint != "" {
		cfg.MinIOEndpoint = f.MinIO.Endpoint
	}
	if f.MinIO.Bucket != "" {
		cfg.MinIOBucket = f.MinIO.Bucket
	}
	if f.MinIO.AccessKey != "" {
		cfg.MinIOAccessKey = f.MinIO.AccessKey
	}
	if f.MinIO.SecretKey != "" {
		cfg.MinIOSecretKey = f.MinIO.SecretKey
	}
	cfg.MinIOUseSSL = f.MinIO.UseSSL
	if f.Auth.JWTAccessSecret != "" {
		cfg.JWTAccessSecret = f.Auth.JWTAccessSecret
	}
	if f.Auth.JWTRefreshSecret != "" {
		cfg.JWTRefreshSecret = f.Auth.JWTRefreshSecret
	}
	if f.Auth.AccessTokenTTL != "" {
		if d, e := time.ParseDuration(f.Auth.AccessTokenTTL); e != nil {
			return fmt.Errorf("auth.access_token_ttl: %w", e)
		} else {
			cfg.AccessTokenTTL = d
		}
	}
	if f.Auth.RefreshTokenTTL != "" {
		if d, e := time.ParseDuration(f.Auth.RefreshTokenTTL); e != nil {
			return fmt.Errorf("auth.refresh_token_ttl: %w", e)
		} else {
			cfg.RefreshTokenTTL = d
		}
	}
	cfg.RecaptchaEnabled = f.Recaptcha.Enabled
	cfg.RecaptchaV2SiteKey = f.Recaptcha.V2SiteKey
	cfg.RecaptchaV2SecretKey = f.Recaptcha.V2SecretKey
	cfg.RecaptchaV3SiteKey = f.Recaptcha.V3SiteKey
	cfg.RecaptchaV3SecretKey = f.Recaptcha.V3SecretKey
	cfg.RecaptchaProxy = f.Recaptcha.Proxy
	if f.Recaptcha.SiteKey != "" {
		cfg.RecaptchaSiteKey = f.Recaptcha.SiteKey
	}
	if f.Recaptcha.SecretKey != "" {
		cfg.RecaptchaSecretKey = f.Recaptcha.SecretKey
	}
	if f.Recaptcha.VerifyURL != "" {
		cfg.RecaptchaVerifyURL = f.Recaptcha.VerifyURL
	}
	if f.Recaptcha.V3MinScore != 0 {
		cfg.RecaptchaV3MinScore = f.Recaptcha.V3MinScore
	}
	return nil
}

func applyEnv(cfg *Config) {
	cfg.AppEnv = env("APP_ENV", cfg.AppEnv)
	cfg.HTTPPort = envInt("HTTP_PORT", cfg.HTTPPort)
	cfg.JudgePort = envInt("JUDGE_PORT", cfg.JudgePort)
	cfg.HTTPAddr = env("HTTP_ADDR", cfg.HTTPAddr)
	cfg.JudgeAddr = env("JUDGE_ADDR", cfg.JudgeAddr)
	cfg.DatabaseURL = env("DATABASE_URL", cfg.DatabaseURL)
	cfg.RedisURL = env("REDIS_URL", cfg.RedisURL)
	cfg.JudgeJobsStream = env("JUDGE_JOBS_STREAM", cfg.JudgeJobsStream)
	cfg.JudgeResultsStream = env("JUDGE_RESULTS_STREAM", cfg.JudgeResultsStream)
	cfg.JudgeGroup = env("JUDGE_GROUP", cfg.JudgeGroup)
	cfg.JudgeConsumer = env("JUDGE_CONSUMER", cfg.JudgeConsumer)
	cfg.JudgeReclaimAfter = envDuration("JUDGE_RECLAIM_AFTER", cfg.JudgeReclaimAfter)
	cfg.JudgeStubConsumer = envBool("JUDGE_STUB_CONSUMER", cfg.JudgeStubConsumer)
	cfg.MinIOEndpoint = env("MINIO_ENDPOINT", cfg.MinIOEndpoint)
	cfg.MinIOBucket = env("MINIO_BUCKET", cfg.MinIOBucket)
	cfg.MinIOAccessKey = env("MINIO_ACCESS_KEY", cfg.MinIOAccessKey)
	cfg.MinIOSecretKey = env("MINIO_SECRET_KEY", cfg.MinIOSecretKey)
	cfg.MinIOUseSSL = envBool("MINIO_USE_SSL", cfg.MinIOUseSSL)
	cfg.JWTAccessSecret = env("JWT_ACCESS_SECRET", cfg.JWTAccessSecret)
	cfg.JWTRefreshSecret = env("JWT_REFRESH_SECRET", cfg.JWTRefreshSecret)
	cfg.AccessTokenTTL = envDuration("ACCESS_TOKEN_TTL", cfg.AccessTokenTTL)
	cfg.RefreshTokenTTL = envDuration("REFRESH_TOKEN_TTL", cfg.RefreshTokenTTL)
	if v := os.Getenv("WEBSOCKET_ALLOWED_ORIGINS"); v != "" {
		cfg.WebSocketAllowedOrigins = split(v)
	}
	cfg.RecaptchaV2SiteKey = env("RECAPTCHA_V2_SITE_KEY", cfg.RecaptchaV2SiteKey)
	cfg.RecaptchaV2SecretKey = env("RECAPTCHA_V2_SECRET_KEY", cfg.RecaptchaV2SecretKey)
	cfg.RecaptchaV3SiteKey = env("RECAPTCHA_V3_SITE_KEY", cfg.RecaptchaV3SiteKey)
	cfg.RecaptchaV3SecretKey = env("RECAPTCHA_V3_SECRET_KEY", cfg.RecaptchaV3SecretKey)
	if proxy, ok := os.LookupEnv("RECAPTCHA_PROXY"); ok {
		cfg.RecaptchaProxy = proxy
	}
	cfg.RecaptchaEnabled = envBool("RECAPTCHA_ENABLED", cfg.RecaptchaEnabled)
	cfg.RecaptchaSiteKey = env("RECAPTCHA_SITE_KEY", cfg.RecaptchaSiteKey)
	cfg.RecaptchaSecretKey = env("RECAPTCHA_SECRET_KEY", cfg.RecaptchaSecretKey)
	cfg.RecaptchaVerifyURL = env("RECAPTCHA_VERIFY_URL", cfg.RecaptchaVerifyURL)
	if v := os.Getenv("RECAPTCHA_V3_MIN_SCORE"); v != "" {
		if x, e := strconv.ParseFloat(v, 64); e == nil && x >= 0 && x <= 1 {
			cfg.RecaptchaV3MinScore = x
		}
	}
	if cfg.HTTPAddr == "" {
		cfg.HTTPAddr = fmt.Sprintf(":%d", cfg.HTTPPort)
	}
	if cfg.JudgeAddr == "" {
		cfg.JudgeAddr = fmt.Sprintf(":%d", cfg.JudgePort)
	}
}
func envInt(k string, d int) int {
	v := os.Getenv(k)
	if v == "" {
		return d
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 65535 {
		return d
	}
	return n
}
func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
func envBool(k string, d bool) bool {
	v := os.Getenv(k)
	if v == "" {
		return d
	}
	b, e := strconv.ParseBool(v)
	if e != nil {
		return d
	}
	return b
}
func envDuration(k string, d time.Duration) time.Duration {
	v := os.Getenv(k)
	if v == "" {
		return d
	}
	x, e := time.ParseDuration(v)
	if e != nil {
		return d
	}
	return x
}
func split(v string) []string {
	if v == "" {
		return []string{"http://localhost:5173"}
	}
	var out []string
	for _, x := range splitComma(v) {
		if x != "" {
			out = append(out, x)
		}
	}
	return out
}
func splitComma(v string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(v); i++ {
		if i == len(v) || v[i] == ',' {
			out = append(out, v[start:i])
			start = i + 1
		}
	}
	return out
}

// RecaptchaSecret selects credentials by policy, with legacy single-key fallback.
func (cfg Config) RecaptchaSecret(v3 bool) string {
	key := cfg.RecaptchaV2SecretKey
	if v3 {
		key = cfg.RecaptchaV3SecretKey
	}
	if key == "" {
		return cfg.RecaptchaSecretKey
	}
	return key
}

// RecaptchaProxyURL returns nil for direct connections. Errors omit the URL
// because proxy credentials may be embedded in it.
func (cfg Config) RecaptchaProxyURL() (*url.URL, error) {
	if cfg.RecaptchaProxy == "" {
		return nil, nil
	}
	u, err := url.Parse(cfg.RecaptchaProxy)
	if err != nil || u.Hostname() == "" {
		return nil, fmt.Errorf("recaptcha.proxy must be an absolute proxy URL")
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
		return u, nil
	default:
		return nil, fmt.Errorf("recaptcha.proxy scheme must be http, https, socks5 or socks5h")
	}
}
