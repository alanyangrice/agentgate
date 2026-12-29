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
	"github.com/alanyangrice/agentgate/internal/admission/redisstore"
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

	// The list of model servers: those in the config file, which never
	// leave it, and, when the config has a server key, those that register
	// themselves and stay only while they keep sending heartbeats.
	// A server whose requests keep failing is set aside for a while, also
	// when it is named in the config file or still sends heartbeats.
	servers := registry.NewLive(cfg.Servers, registry.Limits{
		DropAfter:     cfg.DropAfter,
		SetAsideAfter: cfg.Upstream.SetAsideAfter,
		SetAsideFor:   cfg.Upstream.SetAsideFor,
	}, log)
	var heartbeats http.Handler
	if cfg.ServerKey != "" {
		heartbeats = servers.Handler(cfg.ServerKey)
	}

	// Without a Redis address the waiting line keeps its slot counts in
	// this process only. With one, the counts are also recorded in Redis,
	// so they free themselves if this gateway crashes and a second
	// gateway would see them. Redis being down never stops the gateway:
	// the line then serves from its own counts.
	var admitter admission.Admitter
	var deadLetters admission.DeadLetters
	if cfg.RedisURL == "" {
		admitter = admission.NewMemory(servers, cfg.Admission)
		deadLetters = admission.LoggedDeadLetters{Log: log}
	} else {
		rdb, err := redisstore.Connect(cfg.RedisURL)
		if err != nil {
			return err
		}
		defer func() { _ = rdb.Close() }()
		// Renewing five times per lease leaves room for a few slow or
		// lost renewals before the slots are given up.
		admitter = admission.NewShared(servers, cfg.Admission,
			redisstore.NewSlots(rdb, cfg.LeaseTTL), cfg.LeaseTTL/5, log)
		deadLetters = redisstore.DeadLetters{Redis: rdb, Log: log}
	}
	defer func() { _ = admitter.Close() }()
	// The line and the list of servers as they are at the moment
	// Prometheus asks.
	reg.MustRegister(metrics.State{Line: admitter.Snapshot, Servers: servers.Known})

	srv := &http.Server{
		Addr: cfg.Listen,
		Handler: gateway.New(gateway.Deps{
			Keys:         keys,
			Admitter:     admitter,
			DeadLetters:  deadLetters,
			Estimator:    tokens.Rough{},
			Metrics:      metrics.New(reg),
			Gatherer:     reg,
			Heartbeats:   heartbeats,
			Servers:      servers,
			Models:       cfg.Models,
			MaxBodyBytes: cfg.MaxBodyBytes,
			Upstream:     &http.Client{}, // no overall timeout: replies stream for minutes
			MaxAttempts:  cfg.Upstream.MaxAttempts,
			RetryBackoff: cfg.Upstream.RetryBackoff,
			IdleTimeout:  cfg.Upstream.IdleTimeout,
			StallTimeout: cfg.Upstream.StallTimeout,
			Log:          log,
		}),
		ReadHeaderTimeout: 10 * time.Second,
		// No WriteTimeout: it would cut long streamed replies.
	}
	// Wrapped so that the gateway can be stopped without dropping anyone.
	stopper := gateway.Stoppable(srv.Handler)
	srv.Handler, srv.ConnContext = stopper, stopper.Connection

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	served := make(chan error, 1)
	go func() { served <- srv.ListenAndServe() }()
	log.Info("gateway listening", "addr", cfg.Listen, "fixed_servers", len(cfg.Servers), "servers_may_register", cfg.ServerKey != "", "sources", len(cfg.Keys), "redis", cfg.RedisURL != "")

	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	// Told to stop. Whoever sends requests is told to send them elsewhere
	// and given the handover time to do so. After it no new connection is
	// served, and the requests already here, waiting ones included, are
	// finished (gateway.Stopper). Only then is the door closed. Requests
	// still running at the time limit are cut.
	//
	// From here on a second signal ends the program at once, for someone
	// who pressed Ctrl-C and does not want to wait.
	stop()
	log.Info("shutting down; a second signal stops at once", "handover", cfg.ShutdownHandover.String(), "timeout", cfg.ShutdownTimeout.String())
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	stopper.Stop(shutdownCtx, cfg.ShutdownHandover)
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}
