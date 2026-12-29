package gateway

import (
	"context"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/alanyangrice/agentgate/internal/openai"
)

// Stopper lets a gateway be stopped without a client noticing.
//
// A gateway that simply stopped listening would strand the requests in its
// waiting line: model servers could no longer send it heartbeats, it would
// drop them all from its list, and the line would have nobody to go to. So
// a stopping gateway keeps answering, in two steps.
//
// First the handover. Its health check fails, which tells whoever stands in
// front (a load balancer, the front door) to send new requests elsewhere.
// That takes them a moment to notice, so the requests that still arrive
// are served like any other. Every answer also asks its client to close
// the connection, so that the client's next request is made on a new one.
//
// Then it takes no new connection: a chat request on one is refused with
// 503 and told to come back. A connection that was open before may still
// bring one last request. Its client could not be asked to close it any
// sooner, because the reply it was reading had begun before the gateway
// was told to stop, and refusing that client would cost it an error for
// doing nothing wrong. From here on no more requests can arrive than there
// are such connections, so the gateway is sure to empty, also when clients
// keep sending straight to it. It is closed once the last request is done.
//
// It is a shop near closing time. The sign is turned to "closed" and the
// last people through the door are still let in. Then the door is locked,
// and everyone inside is served before the lights go out. Deliveries at
// the back door (heartbeats) are taken until the end.
type Stopper struct {
	next http.Handler
	// stopping is set from the moment the gateway is told to stop, and
	// shut once the handover is over.
	stopping, shut atomic.Bool
	// clients counts the chat requests in flight, waiting ones included.
	clients atomic.Int64
}

// Stoppable wraps the gateway's handler. The server that uses it must also
// be given Connection as its ConnContext.
func Stoppable(next http.Handler) *Stopper { return &Stopper{next: next} }

// late marks a connection that was opened after the handover.
type late struct{}

// Connection is the server's ConnContext. It notes on each new connection
// whether the door was locked already when it was opened.
func (s *Stopper) Connection(ctx context.Context, _ net.Conn) context.Context {
	if s.shut.Load() {
		return context.WithValue(ctx, late{}, true)
	}
	return ctx
}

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
		if r.Context().Value(late{}) != nil {
			w.Header().Set("Retry-After", "5")
			openai.WriteError(w, http.StatusServiceUnavailable, openai.ErrOverloaded, "this gateway is stopping and takes no new requests; send the request again")
			return
		}
		s.clients.Add(1)
		defer s.clients.Add(-1)
	}
	s.next.ServeHTTP(w, r)
}

// Stop turns the sign to "closed", serves what arrives during the handover,
// then takes no new connection and returns when no chat request is left.
// It returns earlier if ctx ends.
func (s *Stopper) Stop(ctx context.Context, handover time.Duration) {
	s.stopping.Store(true)
	select {
	case <-ctx.Done():
		return
	case <-time.After(handover):
	}
	s.shut.Store(true)
	for s.clients.Load() > 0 {
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}
