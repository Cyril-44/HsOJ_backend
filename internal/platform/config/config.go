package config

import (
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	AuthTrustedProxyCIDRs                                                           []string
	AppEnv, HTTPAddr, DatabaseURL, RedisURL                                         string
	HTTPPort                                                                        int
	JudgeJobsStream, JudgeResultsStream                                             string
	MinIOEndpoint, MinIOAccessKey, MinIOSecretKey, MinIOBucket, JudgeArtifactBucket string
	JudgeArtifactAccessKey, JudgeArtifactSecretKey                                  string
	MinIOUseSSL                                                                     bool
	AuditGeoIPV4Path, AuditGeoIPV6Path                                              string
	JWTAccessSecret, JWTRefreshSecret                                               string
	AccessTokenTTL, RefreshTokenTTL                                                 time.Duration
	RecaptchaEnabled                                                                bool
	RecaptchaAllowedHostnames                                                       []string
	RecaptchaVerifyURL                                                              string
	RecaptchaV2SiteKey, RecaptchaV2SecretKey                                        string
	RecaptchaV3SiteKey, RecaptchaV3SecretKey                                        string
	RecaptchaProxy                                                                  string
	FileImportProxy                                                                 string
	RecaptchaV3MinScore                                                             float64
	ContestBatch                                                                    ContestBatchConfig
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
	if err := cfg.ContestBatch.applyEnv(); err != nil {
		return Config{}, err
	}
	for _, raw := range cfg.AuthTrustedProxyCIDRs {
		if _, err := netip.ParsePrefix(raw); err != nil {
			return Config{}, fmt.Errorf("auth.trusted_proxy_cidrs must contain valid IP CIDRs")
		}
	}
	var err error
	cfg.RecaptchaAllowedHostnames, err = normalizeRecaptchaHostnames(cfg.RecaptchaAllowedHostnames)
	if err != nil {
		return Config{}, fmt.Errorf("recaptcha.allowed_hostnames: %w", err)
	}
	if cfg.RecaptchaEnabled && (cfg.RecaptchaSecret(false) == "" || cfg.RecaptchaSecret(true) == "") {
		return Config{}, fmt.Errorf("RECAPTCHA_V2_SECRET_KEY and RECAPTCHA_V3_SECRET_KEY are required when reCAPTCHA is enabled")
	}
	if _, err := cfg.RecaptchaProxyURL(); err != nil {
		return Config{}, err
	}
	if _, err := cfg.FileImportProxyURL(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func defaults() Config {
	return Config{
		AuthTrustedProxyCIDRs: []string{"127.0.0.0/8", "::1/128"},
		HTTPPort:              8080, RedisURL: "redis://localhost:6379/0",
		JudgeJobsStream: "oj:judge:jobs", JudgeResultsStream: "oj:judge:results",
		JWTAccessSecret: "development-access-secret", JWTRefreshSecret: "development-refresh-secret",
		AccessTokenTTL: 15 * time.Minute, RefreshTokenTTL: 30 * 24 * time.Hour,
		RecaptchaVerifyURL: "https://www.google.com/recaptcha/api/siteverify", RecaptchaV3MinScore: 0.5,
		MinIOBucket:         "hsoj-files",
		JudgeArtifactBucket: "hsoj-judge-artifacts",
		ContestBatch:        DefaultContestBatchConfig(),
	}
}

type fileConfig struct {
	AppEnv      string `yaml:"app_env"`
	HTTPAddr    string `yaml:"http_addr"`
	HTTPPort    int    `yaml:"http_port"`
	DatabaseURL string `yaml:"database_url"`
	RedisURL    string `yaml:"redis_url"`
	Judge       struct {
		JobsStream    string `yaml:"jobs_stream"`
		ResultsStream string `yaml:"results_stream"`
	} `yaml:"judge"`
	MinIO struct {
		Endpoint               string `yaml:"endpoint"`
		AccessKey              string `yaml:"access_key"`
		SecretKey              string `yaml:"secret_key"`
		Bucket                 string `yaml:"bucket"`
		JudgeArtifactBucket    string `yaml:"judge_artifact_bucket"`
		JudgeArtifactAccessKey string `yaml:"judge_artifact_access_key"`
		JudgeArtifactSecretKey string `yaml:"judge_artifact_secret_key"`
		UseSSL                 bool   `yaml:"use_ssl"`
	} `yaml:"minio"`
	Auth struct {
		TrustedProxyCIDRs []string `yaml:"trusted_proxy_cidrs"`
		JWTAccessSecret   string   `yaml:"jwt_access_secret"`
		JWTRefreshSecret  string   `yaml:"jwt_refresh_secret"`
		AccessTokenTTL    string   `yaml:"access_token_ttl"`
		RefreshTokenTTL   string   `yaml:"refresh_token_ttl"`
	} `yaml:"auth"`
	Audit struct {
		GeoIPV4Path string `yaml:"geoip_ipv4_path"`
		GeoIPV6Path string `yaml:"geoip_ipv6_path"`
	} `yaml:"audit"`
	Recaptcha struct {
		Enabled          bool     `yaml:"enabled"`
		AllowedHostnames []string `yaml:"allowed_hostnames"`
		V2SiteKey        string   `yaml:"v2_site_key"`
		V2SecretKey      string   `yaml:"v2_secret_key"`
		V3SiteKey        string   `yaml:"v3_site_key"`
		V3SecretKey      string   `yaml:"v3_secret_key"`
		Proxy            string   `yaml:"proxy"`
		VerifyURL        string   `yaml:"verify_url"`
		V3MinScore       float64  `yaml:"v3_min_score"`
	} `yaml:"recaptcha"`
	FileImport struct {
		Proxy string `yaml:"proxy"`
	} `yaml:"file_import"`
	ContestBatch ContestBatchConfig `yaml:"contest_batch"`
}

func applyFile(cfg *Config, path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	f := fileConfig{ContestBatch: cfg.ContestBatch}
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
	if f.Judge.JobsStream != "" {
		cfg.JudgeJobsStream = f.Judge.JobsStream
	}
	if f.Judge.ResultsStream != "" {
		cfg.JudgeResultsStream = f.Judge.ResultsStream
	}
	if f.MinIO.Endpoint != "" {
		cfg.MinIOEndpoint = f.MinIO.Endpoint
	}
	if f.MinIO.Bucket != "" {
		cfg.MinIOBucket = f.MinIO.Bucket
	}
	if f.MinIO.JudgeArtifactBucket != "" {
		cfg.JudgeArtifactBucket = f.MinIO.JudgeArtifactBucket
	}
	cfg.JudgeArtifactAccessKey = f.MinIO.JudgeArtifactAccessKey
	cfg.JudgeArtifactSecretKey = f.MinIO.JudgeArtifactSecretKey
	if f.MinIO.AccessKey != "" {
		cfg.MinIOAccessKey = f.MinIO.AccessKey
	}
	if f.MinIO.SecretKey != "" {
		cfg.MinIOSecretKey = f.MinIO.SecretKey
	}
	cfg.MinIOUseSSL = f.MinIO.UseSSL
	if f.Audit.GeoIPV4Path != "" {
		cfg.AuditGeoIPV4Path = f.Audit.GeoIPV4Path
	}
	if f.Audit.GeoIPV6Path != "" {
		cfg.AuditGeoIPV6Path = f.Audit.GeoIPV6Path
	}
	if f.Auth.TrustedProxyCIDRs != nil {
		cfg.AuthTrustedProxyCIDRs = f.Auth.TrustedProxyCIDRs
	}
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
	if f.Recaptcha.AllowedHostnames != nil {
		cfg.RecaptchaAllowedHostnames = append([]string{}, f.Recaptcha.AllowedHostnames...)
	}
	cfg.RecaptchaV2SiteKey = f.Recaptcha.V2SiteKey
	cfg.RecaptchaV2SecretKey = f.Recaptcha.V2SecretKey
	cfg.RecaptchaV3SiteKey = f.Recaptcha.V3SiteKey
	cfg.RecaptchaV3SecretKey = f.Recaptcha.V3SecretKey
	cfg.RecaptchaProxy = f.Recaptcha.Proxy
	cfg.FileImportProxy = f.FileImport.Proxy
	if f.Recaptcha.VerifyURL != "" {
		cfg.RecaptchaVerifyURL = f.Recaptcha.VerifyURL
	}
	if f.Recaptcha.V3MinScore != 0 {
		cfg.RecaptchaV3MinScore = f.Recaptcha.V3MinScore
	}
	cfg.ContestBatch = f.ContestBatch
	return cfg.ContestBatch.validate()
}

func applyEnv(cfg *Config) {
	cfg.AppEnv = env("APP_ENV", cfg.AppEnv)
	cfg.HTTPPort = envInt("HTTP_PORT", cfg.HTTPPort)
	cfg.HTTPAddr = env("HTTP_ADDR", cfg.HTTPAddr)
	cfg.DatabaseURL = env("DATABASE_URL", cfg.DatabaseURL)
	cfg.RedisURL = env("REDIS_URL", cfg.RedisURL)
	cfg.JudgeJobsStream = env("JUDGE_JOBS_STREAM", cfg.JudgeJobsStream)
	cfg.JudgeResultsStream = env("JUDGE_RESULTS_STREAM", cfg.JudgeResultsStream)
	cfg.MinIOEndpoint = env("MINIO_ENDPOINT", cfg.MinIOEndpoint)
	cfg.MinIOBucket = env("MINIO_BUCKET", cfg.MinIOBucket)
	cfg.JudgeArtifactBucket = env("JUDGE_ARTIFACT_BUCKET", cfg.JudgeArtifactBucket)
	cfg.JudgeArtifactAccessKey = env("JUDGE_ARTIFACT_ACCESS_KEY", cfg.JudgeArtifactAccessKey)
	cfg.JudgeArtifactSecretKey = env("JUDGE_ARTIFACT_SECRET_KEY", cfg.JudgeArtifactSecretKey)
	cfg.MinIOAccessKey = env("MINIO_ACCESS_KEY", cfg.MinIOAccessKey)
	cfg.MinIOSecretKey = env("MINIO_SECRET_KEY", cfg.MinIOSecretKey)
	cfg.MinIOUseSSL = envBool("MINIO_USE_SSL", cfg.MinIOUseSSL)
	cfg.AuditGeoIPV4Path = env("AUDIT_GEOIP_IPV4_PATH", cfg.AuditGeoIPV4Path)
	cfg.AuditGeoIPV6Path = env("AUDIT_GEOIP_IPV6_PATH", cfg.AuditGeoIPV6Path)
	if raw, ok := os.LookupEnv("AUTH_TRUSTED_PROXY_CIDRS"); ok {
		cfg.AuthTrustedProxyCIDRs = []string{}
		if strings.TrimSpace(raw) != "" {
			for _, cidr := range strings.Split(raw, ",") {
				cfg.AuthTrustedProxyCIDRs = append(cfg.AuthTrustedProxyCIDRs, strings.TrimSpace(cidr))
			}
		}
	}
	cfg.JWTAccessSecret = env("JWT_ACCESS_SECRET", cfg.JWTAccessSecret)
	cfg.JWTRefreshSecret = env("JWT_REFRESH_SECRET", cfg.JWTRefreshSecret)
	cfg.AccessTokenTTL = envDuration("ACCESS_TOKEN_TTL", cfg.AccessTokenTTL)
	cfg.RefreshTokenTTL = envDuration("REFRESH_TOKEN_TTL", cfg.RefreshTokenTTL)
	cfg.RecaptchaV2SiteKey = env("RECAPTCHA_V2_SITE_KEY", cfg.RecaptchaV2SiteKey)
	cfg.RecaptchaV2SecretKey = env("RECAPTCHA_V2_SECRET_KEY", cfg.RecaptchaV2SecretKey)
	cfg.RecaptchaV3SiteKey = env("RECAPTCHA_V3_SITE_KEY", cfg.RecaptchaV3SiteKey)
	cfg.RecaptchaV3SecretKey = env("RECAPTCHA_V3_SECRET_KEY", cfg.RecaptchaV3SecretKey)
	if raw, ok := os.LookupEnv("RECAPTCHA_ALLOWED_HOSTNAMES"); ok {
		cfg.RecaptchaAllowedHostnames = []string{}
		if strings.TrimSpace(raw) != "" {
			cfg.RecaptchaAllowedHostnames = strings.Split(raw, ",")
		}
	}
	if proxy, ok := os.LookupEnv("RECAPTCHA_PROXY"); ok {
		cfg.RecaptchaProxy = proxy
	}
	if proxy, ok := os.LookupEnv("FILE_IMPORT_PROXY"); ok {
		cfg.FileImportProxy = proxy
	}
	cfg.RecaptchaEnabled = envBool("RECAPTCHA_ENABLED", cfg.RecaptchaEnabled)
	cfg.RecaptchaVerifyURL = env("RECAPTCHA_VERIFY_URL", cfg.RecaptchaVerifyURL)
	if v := os.Getenv("RECAPTCHA_V3_MIN_SCORE"); v != "" {
		if x, e := strconv.ParseFloat(v, 64); e == nil && x >= 0 && x <= 1 {
			cfg.RecaptchaV3MinScore = x
		}
	}
	if cfg.HTTPAddr == "" {
		cfg.HTTPAddr = fmt.Sprintf(":%d", cfg.HTTPPort)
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

// NormalizeRecaptchaHostname validates and canonicalizes one exact hostname
// returned by Google or configured as an allowed browser hostname. Ports,
// URLs, wildcards, Unicode and hostname lists are deliberately rejected.
func NormalizeRecaptchaHostname(host string) (string, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return "", fmt.Errorf("hostname is empty")
	}
	if strings.HasSuffix(host, ".") {
		host = strings.TrimSuffix(host, ".")
		if strings.HasSuffix(host, ".") {
			return "", fmt.Errorf("hostname has more than one trailing dot")
		}
	}
	if host == "" || strings.ContainsAny(host, "/\\,@[]?#%") {
		return "", fmt.Errorf("hostname contains an invalid character")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Zone() != "" {
			return "", fmt.Errorf("IP hostname cannot contain a zone")
		}
		return addr.String(), nil
	}
	if strings.Contains(host, ":") {
		return "", fmt.Errorf("hostname must not include a port")
	}

	canonical := strings.ToLower(host)
	if canonical == "localhost" {
		return canonical, nil
	}
	if len(canonical) > 253 {
		return "", fmt.Errorf("hostname exceeds the DNS length limit")
	}
	for _, label := range strings.Split(canonical, ".") {
		if len(label) == 0 || len(label) > 63 {
			return "", fmt.Errorf("hostname has an invalid DNS label length")
		}
		if !asciiAlphaNumeric(label[0]) || !asciiAlphaNumeric(label[len(label)-1]) {
			return "", fmt.Errorf("hostname labels must start and end with a letter or digit")
		}
		for i := 1; i < len(label)-1; i++ {
			if !asciiAlphaNumeric(label[i]) && label[i] != '-' {
				return "", fmt.Errorf("hostname contains an invalid DNS label character")
			}
		}
	}
	return canonical, nil
}

func asciiAlphaNumeric(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= '0' && b <= '9'
}

func normalizeRecaptchaHostnames(hostnames []string) ([]string, error) {
	if len(hostnames) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]struct{}, len(hostnames))
	normalized := make([]string, 0, len(hostnames))
	for _, hostname := range hostnames {
		hostname, err := NormalizeRecaptchaHostname(hostname)
		if err != nil {
			return nil, err
		}
		if _, ok := seen[hostname]; ok {
			continue
		}
		seen[hostname] = struct{}{}
		normalized = append(normalized, hostname)
	}
	return normalized, nil
}

// RecaptchaSecret selects credentials by captcha version.
func (cfg Config) RecaptchaSecret(v3 bool) string {
	if v3 {
		return cfg.RecaptchaV3SecretKey
	}
	return cfg.RecaptchaV2SecretKey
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

// FileImportProxyURL returns nil for direct connections. Errors never include
// the configured URL because it may contain proxy credentials.
func (cfg Config) FileImportProxyURL() (*url.URL, error) {
	return parseProxyURL("file_import.proxy", cfg.FileImportProxy)
}

func parseProxyURL(field, raw string) (*url.URL, error) {
	if raw == "" {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.Hostname() == "" || u.Opaque != "" || u.Fragment != "" || u.RawQuery != "" || (u.Path != "" && u.Path != "/") {
		return nil, fmt.Errorf("%s must be an absolute proxy URL with a host and optional port", field)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("%s scheme must be http, https, socks5 or socks5h", field)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Port() != "" {
		p, err := strconv.Atoi(u.Port())
		if err != nil || p < 1 || p > 65535 {
			return nil, fmt.Errorf("%s has an invalid port", field)
		}
	}
	if strings.Contains(u.Host, "\\") {
		return nil, fmt.Errorf("%s has an invalid authority", field)
	}
	return u, nil
}
