// Command autoscaler starts and stops model servers to follow the load.
//
// Every interval it asks each gateway who is waiting, which conversations
// it has seen and what each server is doing, decides how many servers that
// needs (internal/autoscale), and starts, drains or stops servers to get
// there (internal/autoscale/control). The servers are fake model servers
// run as processes on this machine. Nothing here creates a real machine.
//
// Two autoscalers may run for safety. Give each the same Redis and its own
// -id, and only one of them acts at a time.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/alanyangrice/agentgate/internal/autoscale"
	"github.com/alanyangrice/agentgate/internal/autoscale/control"
	"github.com/alanyangrice/agentgate/internal/autoscale/leader"
	"github.com/alanyangrice/agentgate/internal/autoscale/pool"
	"github.com/alanyangrice/agentgate/internal/core"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("autoscaler stopped", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	var (
		addr     = flag.String("addr", "127.0.0.1:8090", "address for /debug/autoscaler and /healthz; the page has no key, so by default only this machine can read it")
		gateways = flag.String("gateways", "http://localhost:8080", "every gateway to read counts from, separated by commas")
		key      = flag.String("key", "", "a gateway key, for reading the gateways' debug pages")
		interval = flag.Duration("interval", time.Second, "time between looks")

		rule     = flag.String("rule", "forecast", "forecast, react or what-if")
		setting  = flag.String("setting", "balanced", "cheapest, cheap, balanced, fast or fastest")
		minimum  = flag.Int("min", 0, "servers to keep on with nothing to do")
		maximum  = flag.Int("max", autoscale.HardMax, "the most servers to run")
		quiet    = flag.Duration("quiet", 5*time.Minute, "how long fewer servers must have been enough before one is removed")
		active   = flag.Duration("active-for", 10*time.Minute, "how long an agent counts after its last request")
		deadline = flag.Duration("drain-deadline", 10*time.Minute, "how long a draining server may finish its replies before it is stopped anyway")
		emptyFor = flag.Duration("empty-for", 5*time.Second, "how long a draining server must show nothing running before it is stopped")
		startup  = flag.Duration("startup", 3*time.Minute, "how long a server is expected to take to start, until one has been measured")
		giveUp   = flag.Duration("start-timeout", 10*time.Minute, "how long a server may take to start before it is stopped and tried again")
		capFlag  = flag.Float64("spending-cap", 0, "dollars after which every server is stopped; 0 for no cap")
		price    = flag.Float64("price-per-hour", 3.36, "dollars one server costs for an hour")

		command  = flag.String("fakeserver", "fakeserver", "the fake model server program to run")
		dir      = flag.String("dir", filepath.Join(os.TempDir(), "gateway-autoscaler"), "directory that records which servers this autoscaler started")
		ports    = flag.Int("first-port", 9001, "port of the first server; the next ones follow")
		register = flag.String("register", "", "gateways the servers register with, separated by commas (default: every one of -gateways)")
		srvKey   = flag.String("server-key", "", "the gateway's registration key, handed to each server")
		slots    = flag.Int("slots", 2, "requests one server runs at once")
		cache    = flag.Int("cache-tokens", 200_000, "tokens of conversation one server holds")
		read     = flag.Float64("read-speed", 5000, "prompt tokens a server reads in a second")
		load     = flag.Duration("server-startup-delay", 0, "how long each fake server pretends to load its model")
		extra    = flag.String("server-args", "", "more flags for each fake server, separated by spaces")

		redisURL = flag.String("redis", "", "Redis that holds the claim to act; empty when this is the only autoscaler")
		name     = flag.String("id", "", "this autoscaler's name in the claim; needed with -redis")
		ttl      = flag.Duration("claim", 10*time.Second, "how long the claim lasts without being renewed")
	)
	flag.Parse()

	dial, err := autoscale.ParseSetting(*setting)
	if err != nil {
		return err
	}
	limits, err := autoscale.NewLimits(*minimum, *maximum)
	if err != nil {
		return err
	}
	cfg := autoscale.Config{
		Limits: limits, Setting: dial, Shape: autoscale.Shape{Slots: *slots, Cache: autoscale.Tokens(*cache)},
		Quiet: *quiet, DrainDeadline: *deadline, SpendingCap: autoscale.Dollars(*capFlag),
		PricePerHour: autoscale.Dollars(*price), ReadSpeed: *read,
	}
	var chosen autoscale.Rule
	switch *rule {
	case "forecast":
		chosen = autoscale.Forecast{}
	case "react":
		chosen = autoscale.React{Dial: true}
	case "what-if":
		chosen = autoscale.WhatIf{}
	default:
		return fmt.Errorf("unknown rule %q: use forecast, react or what-if", *rule)
	}

	var sources []control.Gateway
	for _, url := range strings.Split(*gateways, ",") {
		if url = strings.TrimRight(strings.TrimSpace(url), "/"); url != "" {
			sources = append(sources, control.Gateway{URL: url, Key: *key})
		}
	}
	if len(sources) == 0 {
		return errors.New("no gateway to read counts from: set -gateways")
	}
	if *register == "" {
		// Every gateway has to hear a server's heartbeats to send it
		// requests, and to tell this autoscaler what the server is doing.
		var all []string
		for _, g := range sources {
			all = append(all, g.URL)
		}
		*register = strings.Join(all, ",")
	}

	// The pool has one place for each server that may ever run. A name
	// from the pool is a server ID from here on.
	var ids []core.ServerID
	port := map[core.ServerID]int{}
	for i := range *maximum {
		id := core.ServerID(fmt.Sprintf("fake-%d", i+1))
		ids, port[id] = append(ids, id), *ports+i
	}
	servers, err := pool.NewLocal(*dir, ids, func(id core.ServerID) *exec.Cmd {
		at := fmt.Sprintf("127.0.0.1:%d", port[id])
		args := []string{
			"-addr", at, "-url", "http://" + at, "-id", string(id), "-register", *register, "-server-key", *srvKey,
			"-slots", fmt.Sprint(*slots), "-cache-tokens", fmt.Sprint(*cache), "-startup-delay", load.String(),
		}
		cmd := exec.Command(*command, append(args, strings.Fields(*extra)...)...)
		cmd.Stderr = os.Stderr
		return cmd
	}, 5*time.Second)
	if err != nil {
		return err
	}

	var lease *leader.Lease
	if *redisURL != "" {
		opt, err := redis.ParseURL(*redisURL)
		if err != nil {
			return fmt.Errorf("-redis: %w", err)
		}
		me, err := leader.ParseID(*name)
		if err != nil {
			return fmt.Errorf("-id: %w", err)
		}
		rdb := redis.NewClient(opt)
		defer func() { _ = rdb.Close() }()
		if lease, err = leader.New(rdb, me, *ttl); err != nil {
			return err
		}
	}

	opt := control.Options{ActiveFor: *active, Startup: *startup, StartTimeout: *giveUp, Service: 30 * time.Second, EmptyFor: *emptyFor}
	c, err := control.New(cfg, chosen, opt, servers, sources, lease, log)
	if err != nil {
		return err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	// The operator's view: what the last look saw, what it decided and
	// why, and the steps it took.
	mux.HandleFunc("GET /debug/autoscaler", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(c.Status())
	})
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	log.Info("autoscaler looking", "gateways", len(sources), "rule", chosen.Name(), "setting", dial.String(), "max", *maximum, "interval", interval.String())
	tick := time.NewTicker(*interval)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			// A gateway that takes the connection and then says
			// nothing must not hold the next look up for ever.
			look, cancel := context.WithTimeout(ctx, max(*interval, 5*time.Second))
			c.Step(look, time.Now())
			cancel()
		case err := <-failed:
			return err
		case <-ctx.Done():
			// The servers are left running. Stopping this program is
			// not a reason to cut replies short, and the autoscaler
			// that takes over, or this one started again, finds them
			// by looking. The claim is given up so that the other one
			// need not wait for it to run out.
			done, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if lease != nil {
				if err := lease.Release(done); err != nil {
					log.Warn("could not give up the claim; it runs out by itself", "error", err)
				}
			}
			return srv.Shutdown(done)
		}
	}
}
