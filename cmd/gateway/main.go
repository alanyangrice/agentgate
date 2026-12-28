// Command gateway runs the gateway: one OpenAI-compatible address in front
// of a set of model servers.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/auth"
	"github.com/alanyangrice/agentgate/internal/config"
	"github.com/alanyangrice/agentgate/internal/gateway"
	"github.com/alanyangrice/agentgate/internal/metrics"
	"github.com/alanyangrice/agentgate/internal/registry"
	"github.com/alanyangrice/agentgate/internal/tokens"
)

func main() {
	configPath := flag.String("config", "config.yaml", "path to the config file")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(*configPath, log); err != nil {
		log.Error("gateway stopped", "error", err)
		os.Exit(1)
	}
}

func run(configPath string, log *slog.Logger) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	keys, err := auth.NewKeyring(cfg.Keys)
	if err != nil {
		return err
	}

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))

	// The in-memory waiting line stands in until the Redis one exists.
	admitter := admission.NewMemory(registry.Static(cfg.Servers), cfg.Admission)
	defer func() { _ = admitter.Close() }()

	srv := &http.Server{
		Addr: cfg.Listen,
		Handler: gateway.New(gateway.Deps{
			Keys:         keys,
			Admitter:     admitter,
			DeadLetters:  admission.LoggedDeadLetters{Log: log},
			Estimator:    tokens.Rough{},
			Metrics:      metrics.New(reg),
			Gatherer:     reg,
			Models:       cfg.Models,
			MaxBodyBytes: cfg.MaxBodyBytes,
			Upstream:     &http.Client{}, // no overall timeout: replies stream for minutes
			MaxAttempts:  cfg.Upstream.MaxAttempts,
			RetryBackoff: cfg.Upstream.RetryBackoff,
			IdleTimeout:  cfg.Upstream.IdleTimeout,
			Log:          log,
		}),
		ReadHeaderTimeout: 10 * time.Second,
		// No WriteTimeout: it would cut long streamed replies.
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	served := make(chan error, 1)
	go func() { served <- srv.ListenAndServe() }()
	log.Info("gateway listening", "addr", cfg.Listen, "servers", len(cfg.Servers), "sources", len(cfg.Keys))

	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	// Stop taking new requests and give running replies time to finish.
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}
