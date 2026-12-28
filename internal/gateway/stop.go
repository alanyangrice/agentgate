package gateway

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"
)

// Stopper lets a gateway be stopped without a client noticing.
//
// A gateway that simply stopped listening would strand the requests in its
// waiting line: model servers could no longer send it heartbeats, it would
// drop them all from its list, and the line would have nobody to go to. So
// a stopping gateway keeps answering. It only tells the world to send new
// requests elsewhere, and it is closed once the requests it has are done.
//
// It is the difference between a shop that locks its door with customers
// still at the tills, and one that turns the sign to "closed" and serves
// everyone who is already inside.
type Stopper struct {
	next     http.Handler
	stopping atomic.Bool
	// clients counts the chat requests in flight, waiting ones included.
	clients atomic.Int64
}

// Stoppable wraps the gateway's handler.
func Stoppable(next http.Handler) *Stopper { return &Stopper{next: next} }

func (s *Stopper) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.stopping.Load() {
		// "Closed" on the sign: whoever checks the gateway's health before
		// sending it requests, such as a load balancer, stops sending.
		if r.URL.Path == "/healthz" {
			http.Error(w, "stopping", http.StatusServiceUnavailable)
			return
		}
		// A client keeps its connection open for its next request, and
		// that connection leads here. Closing it after this answer makes
		// the client connect again, which takes it to the gateway that is
		// taking over.
		w.Header().Set("Connection", "close")
	}
	// Chat requests are the only POSTs. Heartbeats and health checks are
	// not waited for: they never end.
	if r.Method == http.MethodPost {
		s.clients.Add(1)
		defer s.clients.Add(-1)
	}
	s.next.ServeHTTP(w, r)
}

// Stop turns the sign to "closed" and returns when no chat request is left,
// or when ctx ends. The gateway still serves whatever arrives in between.
func (s *Stopper) Stop(ctx context.Context) {
	s.stopping.Store(true)
	for s.clients.Load() > 0 {
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}
