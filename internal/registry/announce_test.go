// These tests state which gateways hear a model server's heartbeat when the
// gateway's name stands for more than one of them, as it does on Kubernetes
// while a gateway is being replaced.
package registry

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"
)

const (
	beat      = 20 * time.Millisecond
	dropAfter = 200 * time.Millisecond
)

// The made-up gateway names in these tests must not be sent to a proxy
// that the environment names.
func init() {
	fromEnvironment := newTransport
	newTransport = func() *http.Transport {
		tr := fromEnvironment()
		tr.Proxy = nil
		return tr
	}
}

// aGateway is a gateway's list of servers, and the address to connect to
// for its heartbeats.
func aGateway(t *testing.T) (*Live, string) {
	t.Helper()
	live := NewLive(nil, Limits{DropAfter: dropAfter}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	mux := http.NewServeMux()
	mux.Handle("PUT /servers/{id}", live.Handler("server-key"))
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return live, ts.Listener.Addr().String()
}

// names stands in for the name service: what the gateway's name stands for
// now, or an error when it cannot be looked up.
type names struct {
	mu    sync.Mutex
	addrs []string
	err   error
}

func (n *names) set(err error, addrs ...string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.addrs, n.err = addrs, err
}

// announce starts a model server's heartbeats to whatever n says the
// gateway's name stands for.
func announce(t *testing.T, n *names) {
	t.Helper()
	old := resolve
	resolve = func(context.Context, string) ([]string, error) {
		n.mu.Lock()
		defer n.mu.Unlock()
		return slices.Clone(n.addrs), n.err
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		self := core.Server{ID: "s1", URL: "http://s1:8000", Slots: 2, CacheTokens: 1000}
		Announce(ctx, "http://gateway:8080", "server-key", self, func() State { return Serving }, beat, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	}()
	t.Cleanup(func() { cancel(); <-done; resolve = old })
}

func lists(live *Live) bool { return len(live.Known()) == 1 }

// within waits up to a second for what to become true.
func within(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("after a second, still not true: %s", what)
}

func TestAHeartbeatReachesEveryGatewayTheNameStandsFor(t *testing.T) {
	a, urlA := aGateway(t)
	b, urlB := aGateway(t)
	n := &names{}
	n.set(nil, urlA, urlB)
	announce(t, n)

	within(t, "both gateways list the model server", func() bool { return lists(a) && lists(b) })
}

// While a gateway is replaced, the new one joins the name and the old one
// leaves it. The new one must learn of the server without anyone telling
// the server, and the old one must stop hearing from it.
func TestAGatewayThatJoinsTheNameIsToldAndOneThatLeavesIsNot(t *testing.T) {
	a, urlA := aGateway(t)
	b, urlB := aGateway(t)
	n := &names{}
	n.set(nil, urlA)
	announce(t, n)
	within(t, "the first gateway lists the model server", func() bool { return lists(a) })
	if lists(b) {
		t.Fatal("a gateway the name does not stand for lists the model server")
	}

	n.set(nil, urlA, urlB)
	within(t, "the gateway that joined lists the model server", func() bool { return lists(b) })

	n.set(nil, urlB)
	within(t, "the gateway that left has dropped the model server", func() bool {
		servers, _ := a.Servers(context.Background())
		return len(servers) == 0
	})
	if servers, _ := b.Servers(context.Background()); len(servers) != 1 {
		t.Fatal("the gateway that stayed lost the model server")
	}
}

// A name service that fails for a moment must not take the server off the
// gateway's list.
func TestALookupThatFailsKeepsTheHeartbeatsGoing(t *testing.T) {
	a, urlA := aGateway(t)
	n := &names{}
	n.set(nil, urlA)
	announce(t, n)
	within(t, "the gateway lists the model server", func() bool { return lists(a) })

	n.set(errors.New("the name service is down"))
	time.Sleep(3 * dropAfter)
	if servers, _ := a.Servers(context.Background()); len(servers) != 1 {
		t.Fatal("the gateway dropped the model server while the name could not be looked up")
	}
}

func TestResolveGivesOneAddressToConnectToForEachIP(t *testing.T) {
	for _, c := range []struct{ gateway, want string }{
		{"http://127.0.0.1:8080", "127.0.0.1:8080"},
		{"http://127.0.0.1", "127.0.0.1:80"},
		{"https://127.0.0.1", "127.0.0.1:443"},
		{"https://[::1]:8443", "[::1]:8443"},
		{"not an address", ""},
	} {
		got, err := resolve(context.Background(), c.gateway)
		if err != nil || !slices.Equal(got, []string{c.want}) {
			t.Errorf("resolve(%q) = %q, %v, want only %q", c.gateway, got, err, c.want)
		}
	}
}

// The gateway is asked for by its name also when its name stands for
// several addresses. A gateway reached over https proves who it is with a
// certificate made out to its name, not to an address, and a proxy in
// front of the gateways tells sites apart by the name it is asked for.
func TestAHeartbeatAsksForTheGatewayByItsName(t *testing.T) {
	live := NewLive(nil, Limits{DropAfter: dropAfter}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	heartbeats := live.Handler("server-key")
	var mu sync.Mutex
	var askedFor, provenAs []string // the Host of each heartbeat, and the name each connection asked a certificate for
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /servers/{id}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		askedFor = append(askedFor, r.Host)
		mu.Unlock()
		heartbeats.ServeHTTP(w, r)
	})
	ts := httptest.NewUnstartedServer(mux)
	ts.TLS = &tls.Config{GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		mu.Lock()
		provenAs = append(provenAs, hello.ServerName)
		mu.Unlock()
		return nil, nil
	}}
	ts.StartTLS() // its certificate is made out to example.com
	defer ts.Close()

	// The server trusts whoever signed the stand-in gateway's certificate.
	oldTransport := newTransport
	newTransport = func() *http.Transport {
		tr := oldTransport()
		tr.TLSClientConfig = &tls.Config{RootCAs: x509.NewCertPool()}
		tr.TLSClientConfig.RootCAs.AddCert(ts.Certificate())
		return tr
	}
	oldResolve := resolve
	resolve = func(context.Context, string) ([]string, error) { return []string{ts.Listener.Addr().String()}, nil }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		self := core.Server{ID: "s1", URL: "http://s1:8000", Slots: 2, CacheTokens: 1000}
		Announce(ctx, "https://example.com:8443", "server-key", self, func() State { return Serving }, beat, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	}()
	t.Cleanup(func() { cancel(); <-done; resolve, newTransport = oldResolve, oldTransport })

	within(t, "the gateway reached over https lists the model server", func() bool { return lists(live) })
	mu.Lock()
	defer mu.Unlock()
	if slices.ContainsFunc(askedFor, func(host string) bool { return host != "example.com:8443" }) {
		t.Errorf("the heartbeats asked for %q, want every one to ask for example.com:8443", askedFor)
	}
	if slices.ContainsFunc(provenAs, func(name string) bool { return name != "example.com" }) {
		t.Errorf("the connections asked the gateway to prove it is %q, want every one to ask for example.com", provenAs)
	}
}

// Each gateway is told how far the server is from that gateway, not from
// the nearest one. With one measurement shared by every sender, a server in
// another cloud would look as near to the far gateway as to the near one.
func TestEachGatewayIsToldTheDelayToItself(t *testing.T) {
	// A heartbeat is given one interval to be answered, so the interval
	// is well above the far gateway's delay.
	const interval, added = 200 * time.Millisecond, 50 * time.Millisecond
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	gateway := func(wait time.Duration) (*Live, string) {
		live := NewLive(nil, Limits{DropAfter: 10 * interval}, quiet)
		heartbeats := live.Handler("server-key")
		mux := http.NewServeMux()
		mux.HandleFunc("PUT /servers/{id}", func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(wait)
			heartbeats.ServeHTTP(w, r)
		})
		ts := httptest.NewServer(mux)
		t.Cleanup(ts.Close)
		return live, ts.Listener.Addr().String()
	}
	near, nearURL := gateway(0)
	far, farURL := gateway(added)

	old := resolve
	resolve = func(context.Context, string) ([]string, error) { return []string{nearURL, farURL}, nil }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		self := core.Server{ID: "s1", URL: "http://s1:8000", Slots: 2, CacheTokens: 1000}
		Announce(ctx, "http://gateway:8080", "server-key", self, func() State { return Serving }, interval, quiet, nil)
	}()
	t.Cleanup(func() { cancel(); <-done; resolve = old })

	// The first heartbeat has nothing to report. From the second on each
	// gateway shows what the server measured on the way to it.
	delay := func(live *Live) time.Duration {
		known := live.Known()
		if len(known) != 1 {
			return 0
		}
		return time.Duration(known[0].DelayMS * float64(time.Millisecond))
	}
	for deadline := time.Now().Add(5 * time.Second); delay(near) == 0 || delay(far) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("after 5 s the near gateway shows a delay of %v and the far one %v, want both measured", delay(near), delay(far))
		}
	}
	if got := delay(far); got < added {
		t.Errorf("the gateway that takes %v to answer is told the server is %v away, want at least %v", added, got, added)
	}
	if got := delay(near); got >= added {
		t.Errorf("the gateway that answers at once is told the server is %v away, want less than %v", got, added)
	}
}
