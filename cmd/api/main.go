package main

import (
	"context"
	"hsoj/internal/api"
	"hsoj/internal/platform/config"
	"log/slog"
	"net"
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
	srv, err := api.NewWithError(cfg)
	if err != nil {
		slog.Error("initialize API", "error", err)
		os.Exit(1)
	}
	defer srv.Close()
	runContext, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		if err := srv.ConsumeJudgeResults(runContext); err != nil && runContext.Err() == nil {
			slog.Error("judge result consumer stopped", "error", err)
		}
	}()
	slog.Info("api listening", "addr", cfg.HTTPAddr)
	server := &http.Server{
		Addr: cfg.HTTPAddr, Handler: srv.Router(), ReadHeaderTimeout: 10 * time.Second,
		// End long-lived event streams when stopping so clients can reconnect
		// without holding graceful shutdown until its deadline.
		BaseContext: func(net.Listener) context.Context { return runContext },
	}
	serverError := make(chan error, 1)
	go func() { serverError <- server.ListenAndServe() }()
	select {
	case e := <-serverError:
		if e != nil && e != http.ErrServerClosed {
			slog.Error("api stopped", "error", e)
			os.Exit(1)
		}
	case <-runContext.Done():
		shutdownContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if e := server.Shutdown(shutdownContext); e != nil {
			slog.Error("api shutdown", "error", e)
		}
	}
}
