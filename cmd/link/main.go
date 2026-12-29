// Command link stands in for the network between two clouds on one
// machine. It forwards TCP connections, holds everything for a delay in
// each direction, and can be cut so that nothing passes while both sides
// keep running (internal/link).
//
//	link -delay 30ms -control 127.0.0.1:7000 \
//	  -forward 127.0.0.1:7001=127.0.0.1:8080 \
//	  -forward 127.0.0.1:7101=127.0.0.1:9101
//
//	curl -X PUT 127.0.0.1:7000/link -d '{"cut": true}'
//	curl -X PUT 127.0.0.1:7000/link -d '{"cut": false, "delay_ms": 60}'
//	curl 127.0.0.1:7000/link
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/alanyangrice/agentgate/internal/link"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	delay := flag.Duration("delay", 0, "how long everything is held, in each direction")
	control := flag.String("control", "127.0.0.1:7000", "address for GET and PUT /link, the switch that cuts the link and sets its delay")
	var forwards [][2]string
	flag.Func("forward", "listen=target: an address to listen on and where to send what arrives; repeat for more", func(s string) error {
		listen, target, ok := strings.Cut(s, "=")
		if !ok || listen == "" || target == "" {
			return fmt.Errorf("want listen=target, such as 127.0.0.1:7001=127.0.0.1:8080")
		}
		forwards = append(forwards, [2]string{listen, target})
		return nil
	})
	flag.Parse()
	if len(forwards) == 0 {
		log.Error("nothing to forward: give at least one -forward listen=target")
		os.Exit(2)
	}

	l := link.New(*delay)
	for _, f := range forwards {
		if _, err := l.Forward(f[0], f[1]); err != nil {
			log.Error("cannot forward", "listen", f[0], "target", f[1], "error", err)
			os.Exit(1)
		}
	}
	log.Info("link forwarding", "forwards", len(forwards), "delay", delay.String(), "control", *control)
	srv := &http.Server{Addr: *control, Handler: l.Handler(), ReadHeaderTimeout: 10 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		log.Error("link stopped", "error", err)
		os.Exit(1)
	}
}
