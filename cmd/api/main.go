package main

import (
	"hsoj/internal/api"
	"hsoj/internal/platform/config"
	"log/slog"
	"net/http"
	"os"
	"time"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		slog.Error("load configuration", "error", err)
		os.Exit(1)
	}
	srv := api.New(cfg)
	slog.Info("api listening", "addr", cfg.HTTPAddr)
	server := &http.Server{Addr: cfg.HTTPAddr, Handler: srv.Router(), ReadHeaderTimeout: 10 * time.Second}
	if e := server.ListenAndServe(); e != nil && e != http.ErrServerClosed {
		slog.Error("api stopped", "error", e)
		os.Exit(1)
	}
}
