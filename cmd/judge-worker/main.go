package main

import (
	"context"
	"github.com/redis/go-redis/v9"
	"hsoj/internal/judge"
	"hsoj/internal/platform/config"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	cfg := config.Load()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client := redis.NewClient(&redis.Options{Addr: cfg.RedisURL})
	w := judge.New(cfg.JudgeJobsStream, cfg.JudgeResultsStream, cfg.JudgeGroup, cfg.JudgeConsumer)
	w.ReclaimAfter = cfg.JudgeReclaimAfter
	if e := w.Run(ctx, client); e != nil && e != context.Canceled {
		slog.Error("worker stopped", "error", e)
		os.Exit(1)
	}
}
