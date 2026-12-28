// Command fakeserver runs one fake model server: the same API as vLLM, with
// made-up text at a chosen speed and no GPU.
package main

import (
	"flag"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/alanyangrice/agentgate/internal/fakeserver"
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
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	srv := &http.Server{
		Addr:              *addr,
		Handler:           fakeserver.New(cfg).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Info("fake model server listening", "addr", *addr, "model", cfg.Model)
	if err := srv.ListenAndServe(); err != nil {
		log.Error("fake model server stopped", "error", err)
		os.Exit(1)
	}
}
