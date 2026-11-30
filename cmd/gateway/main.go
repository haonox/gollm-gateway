// Gateway serves tenant-authenticated chat requests and forwards them to Ollama.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/haonox/gollm-gateway/internal/config"
	"github.com/haonox/gollm-gateway/internal/provider"
	"github.com/haonox/gollm-gateway/internal/provider/ollama"
	"github.com/haonox/gollm-gateway/internal/server"
)

func main() {
	configPath := flag.String("config", "config.yaml", "path to the gateway YAML configuration")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, *configPath, logger)
	stop()
	if err != nil {
		logger.Error("gateway stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, configPath string, logger *slog.Logger) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	clients := make(map[string]provider.Provider, len(cfg.Providers))
	for _, upstream := range cfg.Providers {
		client, err := ollama.New(upstream.BaseURL, upstream.Timeout, upstream.Think)
		if err != nil {
			return fmt.Errorf("create provider %q: %w", upstream.Name, err)
		}
		clients[upstream.Name] = client
	}
	handler, err := server.New(cfg, clients, logger)
	if err != nil {
		return err
	}

	listener, err := net.Listen("tcp", cfg.Server.Addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       cfg.Server.ReadTimeout,
		IdleTimeout:       cfg.Server.IdleTimeout,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}
	logger.Info("gateway listening", "addr", listener.Addr().String())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(listener) }()
	select {
	case err := <-served:
		return fmt.Errorf("serve HTTP: %w", err)
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return errors.Join(fmt.Errorf("shut down HTTP server: %w", err), srv.Close())
		}
		err := <-served
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve HTTP: %w", err)
		}
		return nil
	}
}
