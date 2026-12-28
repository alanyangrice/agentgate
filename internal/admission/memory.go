package admission

import (
	"container/list"
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"

	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/registry"
)

// Policy holds the numbers the admission rule works from. They are the
// plan's proposed defaults and are set in the config file.
type Policy struct {
	// ReplyReserveTokens is the guess of how long a reply will be. Each
	// request reserves its prompt plus this many tokens.
	ReplyReserveTokens int
	// Headroom is the share of each server's cache that is never
	// reserved, from 0 to 1. It absorbs replies that outgrow the guess.
	Headroom float64
}

// Memory is an Admitter that keeps its bookkeeping inside the gateway
// process. Requests are served first come, first served.
//
// It is correct for one gateway and loses nothing when Redis is down,
// because it never uses Redis. It does not survive a gateway restart and
// cannot be shared by two gateways. Priorities and fairness are not here:
// they belong to the Redis waiting line.
type Memory struct {
	reg    registry.Registry
	policy Policy

	mu      sync.Mutex
	usage   map[string]*usage // by server ID
	waiters *list.List        // of *waiter, oldest first
	leases  uint64
}

type usage struct {
	slots  int
	tokens int
}

type waiter struct {
	req   Request
	need  int
	grant chan *memoryLease // buffered, so a grant never blocks the granter
}

// NewMemory returns an in-process waiting line over the servers in reg.
func NewMemory(reg registry.Registry, policy Policy) *Memory {
	return &Memory{
		reg:     reg,
		policy:  policy,
		usage:   make(map[string]*usage),
		waiters: list.New(),
	}
}

// Admit implements Admitter.
func (m *Memory) Admit(ctx context.Context, req Request) (Lease, error) {
	servers, err := m.reg.Servers(ctx)
	if err != nil {
		return nil, fmt.Errorf("admission: list servers: %w", err)
	}
	if len(servers) == 0 {
		return nil, ErrNoServers
	}
	need := m.need(req)
	if !slices.ContainsFunc(servers, func(s core.Server) bool { return s.Slots > 0 && m.budget(s) >= need }) {
		return nil, ErrTooLarge
	}

	w := &waiter{req: req, need: need, grant: make(chan *memoryLease, 1)}
	m.mu.Lock()
	el := m.waiters.PushBack(w)
	m.dispatch(servers)
	m.mu.Unlock()

	select {
	case l := <-w.grant:
		return l, nil
	case <-ctx.Done():
		m.mu.Lock()
		m.waiters.Remove(el) // a no-op if the waiter was already granted
		m.mu.Unlock()
		select {
		case l := <-w.grant:
			// Granted in the same instant the caller gave up.
			l.Release(Result{Outcome: Canceled})
		default:
			// The waiter may have been blocking the ones behind it.
			m.redispatch()
		}
		return nil, ctx.Err()
	}
}

// need is how many tokens a request reserves: its prompt plus the guessed
// reply, never guessing more than the client's own cap.
func (m *Memory) need(req Request) int {
	reply := m.policy.ReplyReserveTokens
	if req.MaxOutputTokens > 0 && req.MaxOutputTokens < reply {
		reply = req.MaxOutputTokens
	}
	return req.PromptTokens + reply
}

// budget is how many tokens of a server may be reserved.
func (m *Memory) budget(s core.Server) int {
	return int(float64(s.CacheTokens) * (1 - m.policy.Headroom))
}

// dispatch grants slots to waiters from the front of the line and stops at
// the first one that does not fit, so a large request is never overtaken
// forever by small ones. The caller holds m.mu.
func (m *Memory) dispatch(servers []core.Server) {
	for el := m.waiters.Front(); el != nil; el = m.waiters.Front() {
		w := el.Value.(*waiter)
		s, ok := m.place(servers, w)
		if !ok {
			return
		}
		u := m.use(s.ID)
		u.slots++
		u.tokens += w.need
		m.leases++
		m.waiters.Remove(el)
		w.grant <- &memoryLease{
			m:        m,
			id:       fmt.Sprintf("mem-%d", m.leases),
			server:   s,
			prompt:   w.req.PromptTokens,
			reserved: w.need,
		}
	}
}

func (m *Memory) redispatch() {
	servers, err := m.reg.Servers(context.Background())
	if err != nil {
		return // the next Admit or Release tries again
	}
	m.mu.Lock()
	m.dispatch(servers)
	m.mu.Unlock()
}

// place picks the server with the most free tokens among those that have a
// free slot and room for the request. Servers in the request's Avoid list
// are skipped unless every server is on it.
func (m *Memory) place(servers []core.Server, w *waiter) (core.Server, bool) {
	avoid := func(s core.Server) bool { return slices.Contains(w.req.Avoid, s.ID) }
	allAvoided := !slices.ContainsFunc(servers, func(s core.Server) bool { return !avoid(s) })

	var best core.Server
	bestFree, found := 0, false
	for _, s := range servers {
		if avoid(s) && !allAvoided {
			continue
		}
		u := m.use(s.ID)
		free := m.budget(s) - u.tokens
		if u.slots >= s.Slots || free < w.need {
			continue
		}
		if !found || free > bestFree || (free == bestFree && s.ID < best.ID) {
			best, bestFree, found = s, free, true
		}
	}
	return best, found
}

func (m *Memory) use(id string) *usage {
	u, ok := m.usage[id]
	if !ok {
		u = &usage{}
		m.usage[id] = u
	}
	return u
}

// Snapshot implements Admitter.
func (m *Memory) Snapshot(ctx context.Context) (Snapshot, error) {
	servers, err := m.reg.Servers(ctx)
	if err != nil {
		return Snapshot{}, fmt.Errorf("admission: list servers: %w", err)
	}
	sort.Slice(servers, func(i, j int) bool { return servers[i].ID < servers[j].ID })

	m.mu.Lock()
	defer m.mu.Unlock()
	snap := Snapshot{Waiting: m.waiters.Len(), Servers: make([]ServerUsage, 0, len(servers))}
	for _, s := range servers {
		u := m.use(s.ID)
		snap.Servers = append(snap.Servers, ServerUsage{
			ID:             s.ID,
			Slots:          s.Slots,
			SlotsInUse:     u.slots,
			CacheTokens:    s.CacheTokens,
			TokensReserved: u.tokens,
		})
	}
	return snap, nil
}

// Close implements Admitter. Memory has no background work to stop.
func (m *Memory) Close() error { return nil }

type memoryLease struct {
	m      *Memory
	id     string
	server core.Server
	prompt int

	// Guarded by m.mu.
	reserved int
	released bool
}

func (l *memoryLease) ID() string          { return l.id }
func (l *memoryLease) Server() core.Server { return l.server }

func (l *memoryLease) Grow(outputTokens int) {
	l.m.mu.Lock()
	defer l.m.mu.Unlock()
	if l.released {
		return
	}
	if extra := l.prompt + outputTokens - l.reserved; extra > 0 {
		l.reserved += extra
		l.m.use(l.server.ID).tokens += extra
	}
}

func (l *memoryLease) Release(Result) {
	l.m.mu.Lock()
	if l.released {
		l.m.mu.Unlock()
		return
	}
	l.released = true
	u := l.m.use(l.server.ID)
	u.slots--
	u.tokens -= l.reserved
	l.m.mu.Unlock()
	l.m.redispatch()
}
