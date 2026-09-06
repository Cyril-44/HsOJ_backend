package config

import (
	"fmt"
	"os"
	"strconv"
	"time"
)

type Config struct {
	AppEnv, HTTPAddr, DatabaseURL, RedisURL                        string
	HTTPPort, JudgePort                                            int
	JudgeAddr                                                      string
	JudgeJobsStream, JudgeResultsStream, JudgeGroup, JudgeConsumer string
	JudgeReclaimAfter                                              time.Duration
	MinIOEndpoint, MinIOAccessKey, MinIOSecretKey                  string
	MinIOUseSSL                                                    bool
	JWTAccessSecret, JWTRefreshSecret                              string
	AccessTokenTTL, RefreshTokenTTL                                time.Duration
	WebSocketAllowedOrigins                                        []string
}

func Load() Config {
	httpPort := envInt("HTTP_PORT", 8080)
	judgePort := envInt("JUDGE_PORT", 9090)
	httpAddr := env("HTTP_ADDR", fmt.Sprintf(":%d", httpPort))
	judgeAddr := env("JUDGE_ADDR", fmt.Sprintf(":%d", judgePort))
	return Config{
		AppEnv: os.Getenv("APP_ENV"), HTTPAddr: httpAddr, HTTPPort: httpPort,
		JudgeAddr: judgeAddr, JudgePort: judgePort,
		DatabaseURL: os.Getenv("DATABASE_URL"), RedisURL: env("REDIS_URL", "localhost:6379"),
		JudgeJobsStream:    env("JUDGE_JOBS_STREAM", "oj:judge:jobs"),
		JudgeResultsStream: env("JUDGE_RESULTS_STREAM", "oj:judge:results"),
		JudgeGroup:         env("JUDGE_GROUP", "judge-workers"),
		JudgeConsumer:      env("JUDGE_CONSUMER", "worker-1"),
		JudgeReclaimAfter:  envDuration("JUDGE_RECLAIM_AFTER", 2*time.Minute),
		MinIOEndpoint:      os.Getenv("MINIO_ENDPOINT"), MinIOAccessKey: os.Getenv("MINIO_ACCESS_KEY"),
		MinIOSecretKey: os.Getenv("MINIO_SECRET_KEY"), MinIOUseSSL: envBool("MINIO_USE_SSL", false),
		JWTAccessSecret:         env("JWT_ACCESS_SECRET", "development-access-secret"),
		JWTRefreshSecret:        env("JWT_REFRESH_SECRET", "development-refresh-secret"),
		AccessTokenTTL:          envDuration("ACCESS_TOKEN_TTL", 15*time.Minute),
		RefreshTokenTTL:         envDuration("REFRESH_TOKEN_TTL", 30*24*time.Hour),
		WebSocketAllowedOrigins: split(os.Getenv("WEBSOCKET_ALLOWED_ORIGINS")),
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
