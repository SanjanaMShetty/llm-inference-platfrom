package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"llm-platform/internal/gateway"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	path := flag.String("config", "config/gateway.json", "gateway config file")
	flag.Parse()
	if err := run(*path); err != nil {
		slog.Error("gateway stopped", "error", err)
		os.Exit(1)
	}
}
func run(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open config: %w", err)
	}
	defer func() { _ = f.Close() }()
	var cfg gateway.Config
	if err = json.NewDecoder(f).Decode(&cfg); err != nil {
		return fmt.Errorf("decode config: %w", err)
	}
	cfg.GatewaySecret = os.Getenv("GATEWAY_SECRET")
	if len(cfg.GatewaySecret) < 32 {
		return errors.New("GATEWAY_SECRET must be at least 32 bytes")
	}
	cfg.RedisPassword = os.Getenv("REDIS_PASSWORD")
	cfg.APIKeys = map[string]string{}
	for _, entry := range strings.Split(os.Getenv("GATEWAY_API_KEYS"), ",") {
		parts := strings.SplitN(strings.TrimSpace(entry), "=", 2)
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			cfg.APIKeys[parts[1]] = parts[0]
		}
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	s, err := gateway.New(cfg, logger)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	go s.Probe(ctx)
	srv := &http.Server{Addr: cfg.Listen, Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 20, BaseContext: func(net.Listener) context.Context { return context.Background() }}
	done := make(chan error, 1)
	go func() { logger.Info("gateway listening", "addr", cfg.Listen); done <- srv.ListenAndServe() }()
	select {
	case err = <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	shutdownCtx, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	if err = srv.Shutdown(shutdownCtx); err != nil {
		_ = srv.Close()
		return err
	}
	return s.Close()
}
