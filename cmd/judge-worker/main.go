package main

import (
	"context"
	"github.com/redis/go-redis/v9"
	"hsoj/internal/judge"
	"hsoj/internal/platform/config"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		slog.Error("load configuration", "error", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client := redis.NewClient(&redis.Options{Addr: cfg.RedisURL})
	w := judge.New(cfg.JudgeJobsStream, cfg.JudgeResultsStream, cfg.JudgeGroup, cfg.JudgeConsumer)
	w.ReclaimAfter = cfg.JudgeReclaimAfter
	health := &http.Server{Addr: cfg.JudgeAddr, Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(rw, r)
			return
		}
		rw.WriteHeader(http.StatusOK)
		_, _ = rw.Write([]byte(`{"status":"ok","service":"judge-worker"}`))
	})}
	go func() {
		if e := health.ListenAndServe(); e != nil && e != http.ErrServerClosed {
			slog.Error("worker health server stopped", "error", e)
			stop()
		}
	}()
	if !cfg.JudgeStubConsumer {
		// The external judge fleet owns the jobs stream; running the stub
		// consume loop here would steal messages out of its consumer group.
		slog.Info("stub consumer disabled; external judge fleet owns the jobs stream",
			"stream", cfg.JudgeJobsStream, "group", cfg.JudgeGroup)
		<-ctx.Done()
	} else if e := w.Run(ctx, client); e != nil && e != context.Canceled {
		slog.Error("worker stopped", "error", e)
		os.Exit(1)
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = health.Shutdown(shutdownCtx)
}
