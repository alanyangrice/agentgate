// Command frontdoor gives a client one address for two gateways. It runs on
// the client's own machine, passes each request to the first gateway that is
// healthy, and moves to the next one when that gateway dies.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/alanyangrice/agentgate/internal/frontdoor"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8090", "address clients connect to")
	gateways := flag.String("gateways", "", "the gateways' addresses, the preferred one first, separated by commas, such as http://gateway-a:8080,http://gateway-b:8080")
	cfg := frontdoor.Config{}
	flag.DurationVar(&cfg.CheckEvery, "check-every", time.Second, "time between health checks of each gateway")
	flag.IntVar(&cfg.Fall, "fall", 2, "failed health checks in a row before a gateway is taken out of use")
	flag.IntVar(&cfg.Rise, "rise", 3, "passed health checks in a row before a gateway is used again")
	flag.IntVar(&cfg.GiveUp, "give-up", 15, "health checks in a row with no answer at all before the replies running through a gateway are ended")
	flag.Int64Var(&cfg.MaxBodyBytes, "max-body-bytes", 64<<20, "largest request body passed on")
	flag.Parse()

	cfg.Log = slog.New(slog.NewJSONHandler(os.Stderr, nil))
	var err error
	if cfg.Gateways, err = parseGateways(*gateways); err != nil {
		cfg.Log.Error("cannot start", "error", err)
		os.Exit(2)
	}
	door, err := frontdoor.New(cfg)
	if err != nil {
		cfg.Log.Error("cannot start", "error", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go door.Watch(ctx)
	srv := &http.Server{
		Addr:              *listen,
		Handler:           door,
		ReadHeaderTimeout: 10 * time.Second,
		// No WriteTimeout: it would cut long streamed replies.
	}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	cfg.Log.Info("front door listening", "addr", *listen, "gateways", *gateways)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		cfg.Log.Error("front door stopped", "error", err)
		os.Exit(1)
	}
}

// parseGateways turns the -gateways flag into addresses. This is where a
// gateway's address enters the program, so it is checked here.
func parseGateways(list string) ([]*url.URL, error) {
	var out []*url.URL
	for _, s := range strings.Split(list, ",") {
		u, err := url.Parse(strings.TrimSpace(s))
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("-gateways needs full addresses such as http://host:8080, separated by commas; got %q", s)
		}
		out = append(out, u)
	}
	return out, nil
}
