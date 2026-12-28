package registry

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"sync"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"
)

// Live is a Registry that model servers join by themselves.
//
// A server says "I exist, here is my address and my size" by sending a
// heartbeat, and it keeps saying so. The first heartbeat registers it, and
// every later one is the same call, so a server does not need to know
// whether the gateway has heard of it before or has just restarted. A
// server that stays silent for longer than the limit is dropped: it is
// given no new requests until it is heard from again.
//
// It works like a roll call that never ends. Nobody has to report a death,
// which matters because a machine that loses power cannot report anything.
// The price is the limit itself: a dead server is still offered requests
// until the limit has passed, and those requests fail and are retried.
//
// Dropping a server only stops new requests going to it. Requests already
// running there are left alone. They finish if the server is in fact
// alive, and fail by themselves if it is not.
type Live struct {
	dropAfter time.Duration
	log       *slog.Logger

	mu      sync.Mutex
	members map[core.ServerID]*member
}

type member struct {
	server core.Server
	heard  time.Time
	// fixed is true for a server listed in the config file. It sends no
	// heartbeats and is never dropped.
	fixed bool
}

// NewLive returns a registry that starts with the fixed servers and drops
// any other server that has sent no heartbeat for dropAfter.
func NewLive(fixed []core.Server, dropAfter time.Duration, log *slog.Logger) *Live {
	r := &Live{dropAfter: dropAfter, log: log, members: make(map[core.ServerID]*member)}
	for _, s := range fixed {
		r.members[s.ID] = &member{server: s, fixed: true}
	}
	return r
}

// Heartbeat records that the server is alive now. It adds a server that is
// not known yet, and takes over the address and size of one that is, so a
// server that comes back changed is seen as it is now.
func (r *Live) Heartbeat(s core.Server) error {
	if u, err := url.Parse(s.URL); s.ID == "" || err != nil || u.Scheme == "" || u.Host == "" || s.Slots <= 0 || s.CacheTokens <= 0 {
		return errors.New("a model server needs an id, a full url such as http://host:port, and slots and cache_tokens above 0")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.members[s.ID]
	switch {
	case m == nil:
		r.members[s.ID] = &member{server: s, heard: time.Now()}
		r.log.Info("model server registered", "server", s.ID, "url", s.URL, "slots", s.Slots, "cache_tokens", s.CacheTokens)
	case m.fixed:
		return fmt.Errorf("the id %q belongs to a model server listed in the gateway's config file", s.ID)
	default:
		m.server, m.heard = s, time.Now()
	}
	return nil
}

// Servers implements Registry. It is also where silent servers are dropped:
// the list is asked for every time a request is placed, so there is no
// need for a clock of its own.
func (r *Live) Servers(context.Context) ([]core.Server, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]core.Server, 0, len(r.members))
	for id, m := range r.members {
		if silent := time.Since(m.heard); !m.fixed && silent > r.dropAfter {
			delete(r.members, id)
			r.log.Warn("model server dropped: no heartbeat", "server", id, "silent_seconds", silent.Seconds())
			continue
		}
		out = append(out, m.server)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// heartbeat is the body of a heartbeat. The server's ID is in the address:
// PUT /servers/{id}.
type heartbeat struct {
	URL         string `json:"url"`
	Slots       int    `json:"slots"`
	CacheTokens int    `json:"cache_tokens"`
}

// Handler serves PUT /servers/{id}, the address model servers send their
// heartbeats to. Each one must carry key, because whoever registers a
// server is sent prompts.
func (r *Live) Handler(key string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if subtle.ConstantTimeCompare([]byte(req.Header.Get("Authorization")), []byte("Bearer "+key)) != 1 {
			http.Error(w, "missing or wrong server key; send it as \"Authorization: Bearer <key>\"", http.StatusUnauthorized)
			return
		}
		// Fields this gateway does not know are ignored, so that a newer
		// model server can say more without being refused.
		var hb heartbeat
		if err := json.NewDecoder(io.LimitReader(req.Body, 1<<16)).Decode(&hb); err != nil {
			http.Error(w, "the body must be JSON with url, slots and cache_tokens", http.StatusBadRequest)
			return
		}
		id, err := core.ParseServerID(req.PathValue("id"))
		if err == nil {
			err = r.Heartbeat(core.Server{ID: id, URL: hb.URL, Slots: hb.Slots, CacheTokens: hb.CacheTokens})
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// Announce is the model server's side: it sends a heartbeat for self to the
// gateway every interval until ctx ends. A gateway that cannot be reached
// is simply tried again, so the two can start in either order and either
// can restart.
//
// A heartbeat means "send me requests", not "my process is running". So
// none is sent while ready reports false, such as while the model is still
// loading, and the gateway then leaves the server off its list.
//
// vLLM does not do this by itself. On a real GPU machine a small program
// beside vLLM would call Announce. The fake model server calls it directly.
func Announce(ctx context.Context, gatewayURL, key string, self core.Server, ready func() bool, interval time.Duration, log *slog.Logger) {
	client := &http.Client{Timeout: interval}
	body, _ := json.Marshal(heartbeat{URL: self.URL, Slots: self.Slots, CacheTokens: self.CacheTokens})
	beat := func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, gatewayURL+"/servers/"+url.PathEscape(string(self.ID)), bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			why, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			return fmt.Errorf("the gateway answered %s: %s", resp.Status, bytes.TrimSpace(why))
		}
		return nil
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	refused := false
	for {
		// Only a change is logged, or a gateway that is down for an hour
		// would fill the log with one line a second.
		if !ready() {
			// Nothing to say yet.
		} else if err := beat(); (err != nil) != refused && ctx.Err() == nil {
			refused = err != nil
			if refused {
				log.Warn("heartbeat to the gateway failed; trying again", "error", err)
			} else {
				log.Info("the gateway has this model server on its list", "server", self.ID)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
