package main

import (
	"hsoj/internal/api"
	"hsoj/internal/platform/config"
	"log/slog"
	"net/http"
	"os"
)

func main() {
	cfg := config.Load()
	srv := api.New(cfg)
	slog.Info("api listening", "addr", cfg.HTTPAddr)
	if e := http.ListenAndServe(cfg.HTTPAddr, srv.Router()); e != nil {
		slog.Error("api stopped", "error", e)
		os.Exit(1)
	}
}
