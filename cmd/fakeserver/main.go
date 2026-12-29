// Command fakeserver runs one fake model server: the same API as vLLM, with
// made-up text at a chosen speed and no GPU.
package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/fakeserver"
	"github.com/alanyangrice/agentgate/internal/registry"
)

func main() {
	addr := flag.String("addr", ":9001", "address to serve on")
	cfg := fakeserver.Config{}
	flag.StringVar(&cfg.Model, "model", "fake-model", "model name to answer for")
	flag.DurationVar(&cfg.StartupDelay, "startup-delay", 0, "how long to answer \"not ready\" after starting")
	flag.Float64Var(&cfg.Behavior.TokensPerSecond, "tokens-per-second", 50, "reply speed; 0 for no delay")
	flag.Float64Var(&cfg.Behavior.PromptTokensPerSecond, "prompt-tokens-per-second", 0, "prompt reading speed; 0 for instant")
	flag.IntVar(&cfg.Behavior.ReplyTokens, "reply-tokens", 64, "reply length when the request sets no cap")
	flag.IntVar(&cfg.CacheTokens, "cache-tokens", 0, "tokens the running requests may hold in memory together; 0 for no limit")
	// With -register the server adds itself to a gateway's list and keeps
	// itself there with heartbeats, in place of being listed in the
	// gateway's config file.
	// With two gateways it registers with both, so that each has the list
	// in its own memory and neither depends on the other, or on Redis, to
	// know which model servers exist.
	gateways := flag.String("register", "", "gateway addresses to register with, separated by commas, such as http://localhost:8080; empty for none")
	key := flag.String("server-key", "", "the gateway's registration key")
	self := core.Server{}
	id := flag.String("id", "", "name to register under, such as fake-1")
	flag.StringVar(&self.URL, "url", "", "address the gateway reaches this server at, such as http://localhost:9001")
	flag.IntVar(&self.Slots, "slots", 2, "how many requests at once to tell the gateway this server runs")
	interval := flag.Duration("heartbeat", time.Second, "time between heartbeats to the gateway")
	cloud := flag.String("cloud", "", "the place this server runs in, such as aws or azure, to tell the gateway; empty to say nothing")
	// A machine in another cloud that has lost its way to every gateway
	// serves nobody and still costs money. Whoever started it may have
	// lost its way to it as well, or be gone. So it can be told to turn
	// itself off. A real machine would have to do that through its
	// cloud: on Azure a machine shut down from inside is still paid for
	// until it is deallocated.
	silence := flag.Duration("stop-after-silence", 0, "exit when no gateway has taken a heartbeat for this long, counted from the start; 0 to stay up. Needs -register")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	fake := fakeserver.New(cfg)
	if *gateways != "" {
		// The size it reports is its real memory limit, so -cache-tokens
		// must be set for a server that registers.
		self.CacheTokens = cfg.CacheTokens
		var err error
		if self.ID, err = core.ParseServerID(*id); err != nil {
			log.Error("cannot register: set -id", "error", err)
			os.Exit(2)
		}
		if *cloud != "" {
			if self.Cloud, err = core.ParseCloudName(*cloud); err != nil {
				log.Error("cannot register", "error", err)
				os.Exit(2)
			}
		}
		// Its heartbeats say what it is doing: still loading, serving,
		// or draining after PUT /fake/drain.
		state := func() registry.State {
			switch {
			case !fake.Ready():
				return registry.Starting
			case fake.Draining():
				return registry.Draining
			default:
				return registry.Serving
			}
		}
		// taken notes when a gateway, any of them, last took a heartbeat.
		// The time is kept as time since the program began, which Go
		// reads from a clock that only runs forward. The time of day can
		// be set back or ahead while the server runs, and a jump ahead
		// would look like a long silence and turn a healthy server off.
		began := time.Now()
		var heard atomic.Int64
		taken := func() { heard.Store(int64(time.Since(began))) }
		for _, gateway := range strings.Split(*gateways, ",") {
			go registry.Announce(context.Background(), strings.TrimSpace(gateway), *key, self, state, *interval, log, taken)
		}
		if *silence > 0 {
			go func() {
				for range time.Tick(min(*silence/4, time.Second)) {
					if silent := time.Since(began) - time.Duration(heard.Load()); silent > *silence {
						log.Warn("no gateway has taken a heartbeat; turning off", "server", self.ID, "silent_seconds", silent.Seconds())
						os.Exit(0)
					}
				}
			}()
		}
	} else if *silence > 0 {
		log.Error("-stop-after-silence needs -register: a server that sends no heartbeats cannot tell that it has lost the gateways")
		os.Exit(2)
	}
	srv := &http.Server{
		Addr:              *addr,
		Handler:           fake.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	served := make(chan error, 1)
	go func() { served <- srv.ListenAndServe() }()
	log.Info("fake model server listening", "addr", *addr, "model", cfg.Model)
	select {
	case err := <-served:
		log.Error("fake model server stopped", "error", err)
		os.Exit(1)
	case <-ctx.Done():
	}
	stop() // a second Ctrl-C ends it at once

	// Told to stop, which is how Kubernetes removes a server it no longer
	// wants. A server that just exited would cut the replies it is writing.
	// So it drains itself first: its heartbeats say "draining", the gateway
	// stops sending it requests, and it leaves when its last reply is done.
	// Whoever told it to stop decides how long that may take.
	log.Info("told to stop: draining")
	fake.Drain()
	if *gateways != "" {
		// Two heartbeats, so that every gateway has heard before the door
		// is closed to new requests.
		time.Sleep(2 * *interval)
	}
	_ = srv.Shutdown(context.Background())
}
