package admission

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/registry"
)

// Policy holds the numbers the admission and ordering rules work from. They
// are the plan's proposed defaults and are set in the config file. The
// ordering numbers are all optional: left at zero, that part of the rule is
// off.
type Policy struct {
	// ReplyReserveTokens is the guess of how long a reply will be. Each
	// request reserves its prompt plus this many tokens.
	ReplyReserveTokens int
	// Headroom is the share of each server's cache that is never
	// reserved, from 0 to 1. It absorbs replies that outgrow the guess.
	Headroom float64
	// InteractiveSlots is how many slots, counted across all servers,
	// are kept free for interactive sources. Background work never takes
	// them, so a person's question does not wait behind a full swarm.
	InteractiveSlots int
	// PromoteAfter is how long a background request waits before it is
	// ordered like an interactive one, so that nothing waits forever.
	PromoteAfter time.Duration
	// SmallTokens is the longest prompt that still counts as small.
	SmallTokens int
	// SmallHeadStart is how much earlier a small request is treated as
	// having arrived.
	SmallHeadStart time.Duration
	// PromptTokensPerSecond is how fast a server is taken to read the
	// part of a prompt that is not in its cache. The routing rule uses
	// it to turn "tokens not cached" into "seconds until the first
	// token" (route.go). At 0, reading counts as instant, and a
	// conversation goes back to the server that holds it only when that
	// server has room.
	PromptTokensPerSecond float64
	// MoveMargin is how clear the gain must be before a conversation
	// leaves the server that holds it: another server must be expected
	// to answer sooner by more than MoveMargin times the extra reading
	// the move costs. It is a multiple and not a length of time, so that
	// a conversation that costs little to read again never waits long
	// (route.go). At 0 a conversation moves for any gain.
	MoveMargin float64
	// WaitForServer is how long a request stays in line while no server
	// is listed. An autoscaler that stops every server when nothing runs
	// needs it: the first request of the day is what makes a server
	// start, and it has to still be there when the server is ready. A
	// request that was in line when the last server left gets the same
	// time, counted from then. At 0 a request that arrives while no
	// server is listed is refused at once, and one already in line waits
	// with no limit, as it did before this setting existed.
	WaitForServer time.Duration
}

// Held is one slot a gateway holds on a server.
type Held struct {
	// ID is the lease's ID.
	ID LeaseID `json:"id"`
	// Server is the ID of the server the slot is on.
	Server core.ServerID `json:"server"`
	// Tokens is how many tokens the lease reserves there.
	Tokens int `json:"tokens"`
}

// Take is a slot a gateway wants, with the server's limits, so that a
// ledger can refuse it when other gateways have already filled the server.
type Take struct {
	Held
	// SlotLimit is how many requests the server runs at once.
	SlotLimit int `json:"slot_limit"`
	// TokenLimit is how many of the server's tokens may be reserved.
	TokenLimit int `json:"token_limit"`
}

// Usage is how much of one server is in use.
type Usage struct {
	Slots  int `json:"slots"`
	Tokens int `json:"tokens"`
}

// Ledger is a record of slots that every gateway shares, so that two
// gateways never fill the same server twice over. The Redis one is in
// package redisstore.
//
// Each gateway is the authority on the slots it holds itself. The ledger is
// where gateways see each other's slots, and where taking one more is a
// single step that nothing can interleave with.
type Ledger interface {
	// Sync does three things as one step. It replaces what the ledger
	// has for this gateway with held, which also renews this gateway's
	// claim on those slots: a gateway that stops calling Sync loses them
	// after a while. If take is not nil, it adds that slot when the
	// server still has room, counting every gateway, and reports whether
	// it did. It returns what the other gateways hold, by server ID.
	Sync(ctx context.Context, gateway GatewayID, held []Held, take *Take) (others map[core.ServerID]Usage, granted bool, err error)
}

// errClosed is what a waiting Admit returns when the line is closed.
var errClosed = errors.New("admission: the waiting line is closed")

// recheck is how often the line looks again when nothing has told it to.
// Most changes wake it at once: a request arriving, a slot coming free. A
// few do not: a model server that registers or is dropped, and a request
// that has waited long enough to change its mind (route.go). For those, a
// tenth of a second late is soon enough.
const recheck = 100 * time.Millisecond

// ledgerTimeout bounds one call to the ledger. A ledger that hangs must not
// hold up the line for long: after this the gateway serves from its own
// counts.
const ledgerTimeout = time.Second

// Line is the waiting line. It decides the order requests are served in
// (see order.go) and keeps count of the slots this gateway holds.
//
// The line of waiting requests lives in the gateway's memory, because a
// waiting request is an open connection to this gateway and cannot move to
// another one. What can be shared is the count of slots in use. NewMemory
// gives a line that knows only its own slots, which is correct for a single
// gateway. NewShared also records them in a Ledger.
type Line struct {
	id     GatewayID // names this gateway in the ledger and in lease IDs
	reg    registry.Registry
	policy Policy
	ledger Ledger // nil for a line that is alone
	every  time.Duration
	log    *slog.Logger

	kick    chan struct{} // wakes run; holds at most one pending wake
	done    chan struct{} // closed by Close
	stopped chan struct{} // closed when run has returned
	closing sync.Once

	mu       sync.Mutex
	waiters  []*waiter
	arrivals uint64                     // counts waiters, to break ties in arrival order
	held     map[LeaseID]*lease         // this gateway's leases, by ID
	leases   uint64                     // counts leases, to number them
	others   map[core.ServerID]Usage    // what other gateways hold, as last seen in the ledger
	turns    map[core.SourceName]uint64 // by source name: the value of turn when it last got a slot
	turn     uint64
	caches   map[core.ServerID]*cache // by server ID: what that server is believed to have cached
	seen     map[uint64]sighting      // by conversation: its latest request
	moved    int                      // requests given another server than their conversation's last one
	// hold is a running average of how many seconds a request holds its
	// slot, from grant to release. 0 until the first reply has finished.
	hold float64
	// unpublished is true when held has changed in a way the ledger has
	// not been told about.
	unpublished bool
	// alone is true while the ledger cannot be reached. The line then
	// serves from its own counts and ignores other gateways.
	alone bool
	// lostTouch is set when the ledger has just failed a call. One lost
	// answer looks the same as the start of an outage, so the line asks
	// again straight away, once, and after that only at each renewal.
	lostTouch bool
	// probing is true while a probe is asking whether the ledger is back.
	probing bool
	probes  sync.WaitGroup
}

// sighting is the latest request of one conversation.
type sighting struct {
	prompt int
	at     time.Time
	// server is where the conversation's last request to get a slot was
	// sent, and empty until one has.
	server core.ServerID
}

// rememberFor is how long a conversation is reported after its last
// request. An autoscaler decides for itself how long a quiet agent still
// counts, so this only has to be longer than any such time. Half an hour
// also bounds what the line keeps.
const rememberFor = 30 * time.Minute

type waiter struct {
	req     Request
	need    int
	arrival uint64
	grant   chan *lease // buffered, so handing over a lease never blocks
	// declined is when the waiter first passed up a server with room to
	// wait for a busy one that holds its conversation. Zero if it never
	// has.
	declined time.Time
	// gone is set, under Line.mu, when the caller stopped waiting.
	gone bool
	// unjudged means it arrived while no server was listed, so nobody
	// has yet checked that some server could ever hold it. refuse is how
	// the line tells it, later, that none can or that none came.
	unjudged bool
	refuse   chan error // buffered, like grant
	// stranded is since when no listed server could hold it, however
	// long it waited. Zero while one could.
	stranded time.Time
	// joined is when this try joined the line. A retry keeps its
	// request's Enqueued, and gets the full wait for a server again.
	joined time.Time
}

// NewMemory returns a waiting line for a gateway that is alone. It keeps
// everything in the gateway process: nothing survives a restart, and
// nothing is shared with a second gateway.
func NewMemory(reg registry.Registry, policy Policy) *Line {
	return newLine(reg, policy, nil, 0, slog.New(slog.DiscardHandler))
}

// NewShared returns a waiting line that records its slots in ledger, so
// that other gateways see them and so that they free themselves if this
// gateway crashes. It talks to the ledger at least once every interval.
//
// When the ledger cannot be reached the line carries on from its own
// counts, exactly as a NewMemory line would, and tells the ledger what it
// holds as soon as the ledger is back.
func NewShared(reg registry.Registry, policy Policy, ledger Ledger, every time.Duration, log *slog.Logger) *Line {
	return newLine(reg, policy, ledger, every, log)
}

func newLine(reg registry.Registry, policy Policy, ledger Ledger, every time.Duration, log *slog.Logger) *Line {
	var id [6]byte
	_, _ = rand.Read(id[:])
	m := &Line{
		id:      GatewayID("gw-" + hex.EncodeToString(id[:])),
		reg:     reg,
		policy:  policy,
		ledger:  ledger,
		every:   every,
		log:     log,
		kick:    make(chan struct{}, 1),
		done:    make(chan struct{}),
		stopped: make(chan struct{}),
		held:    make(map[LeaseID]*lease),
		turns:   make(map[core.SourceName]uint64),
		caches:  make(map[core.ServerID]*cache),
		seen:    make(map[uint64]sighting),
	}
	go m.run()
	return m
}

// Admit implements Admitter.
func (m *Line) Admit(ctx context.Context, req Request) (Lease, error) {
	servers, err := m.reg.Servers(ctx)
	if err != nil {
		return nil, fmt.Errorf("admission: list servers: %w", err)
	}
	need := m.need(req)
	if len(servers) > 0 && !m.fits(servers, need) {
		return nil, ErrTooLarge
	}
	// The conversation is noted before anything can refuse it for want
	// of a server. With every server stopped, this note is the only sign
	// an autoscaler gets that someone is asking.
	m.note(req, time.Now())
	if len(servers) == 0 && m.policy.WaitForServer <= 0 {
		return nil, ErrNoServers
	}
	if req.Enqueued.IsZero() {
		req.Enqueued = time.Now()
	}

	w := &waiter{req: req, need: need, grant: make(chan *lease, 1), refuse: make(chan error, 1), unjudged: len(servers) == 0, joined: time.Now()}
	m.mu.Lock()
	m.arrivals++
	w.arrival = m.arrivals
	m.waiters = append(m.waiters, w)
	m.mu.Unlock()
	m.wake()

	select {
	case l := <-w.grant:
		return l, nil
	case err = <-w.refuse:
	case <-ctx.Done():
		err = ctx.Err()
	case <-m.done:
		err = errClosed
	}
	m.mu.Lock()
	w.gone = true // from here on, dispatch will not hand w a lease
	m.waiters = slices.DeleteFunc(m.waiters, func(o *waiter) bool { return o == w })
	m.mu.Unlock()
	select {
	case l := <-w.grant:
		// Granted in the same instant the caller gave up.
		l.Release(Result{Outcome: Canceled})
	default:
		// The waiter may have been holding up the ones behind it.
		m.wake()
	}
	return nil, err
}

// note records the latest request of a conversation, and forgets the
// conversations that have been silent for rememberFor.
func (m *Line) note(req Request, now time.Time) {
	if req.Conversation == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.seen[req.Conversation] // keeps the server its last request went to
	s.prompt, s.at = req.PromptTokens, now
	m.seen[req.Conversation] = s
	for id, s := range m.seen {
		if now.Sub(s.at) > rememberFor {
			delete(m.seen, id)
		}
	}
}

// sent notes which server a conversation's request was given, and counts
// the request as moved when that is not where the one before it went. The
// caller holds m.mu.
//
// It is counted here, where the slot is handed over, and not where the
// server is chosen: a choice the ledger refuses sends nothing anywhere.
func (m *Line) sent(conversation uint64, server core.ServerID) {
	s, ok := m.seen[conversation]
	if !ok {
		return // names no conversation, or was forgotten while it waited
	}
	if s.server != "" && s.server != server {
		m.moved++
	}
	s.server = server
	m.seen[conversation] = s
}

// fits reports whether any of the servers could ever hold a request that
// reserves need tokens.
func (m *Line) fits(servers []core.Server, need int) bool {
	return slices.ContainsFunc(servers, func(s core.Server) bool { return s.Slots > 0 && m.budget(s) >= need })
}

// judge settles the requests that no listed server can hold, however long
// they wait. The caller holds m.mu.
//
// A request that arrived while no server was listed has not been checked
// against any. Once a server is listed it is checked as it would have been
// on arrival, and one that no server can hold is refused as too large.
//
// Any other request is stranded while no listed server can hold it: the
// list is empty, or the only server large enough has left it. The server
// may come back, so the request is not refused at once. If a wait for a
// server is allowed, it is refused once it has been stranded for
// WaitForServer. That covers the first server of the day dying just after
// it registered. The limit is one rule for every request in line, because
// a rule for some of them leaves the others waiting for ever. Meanwhile a
// stranded request holds nobody back (see next).
func (m *Line) judge(servers []core.Server, now time.Time) {
	m.waiters = slices.DeleteFunc(m.waiters, func(w *waiter) bool {
		switch {
		case m.fits(servers, w.need):
			w.unjudged, w.stranded = false, time.Time{}
			return false
		case w.unjudged && len(servers) > 0:
			w.refuse <- ErrTooLarge
			return true
		case w.stranded.IsZero():
			w.stranded = now
		}
		if m.policy.WaitForServer <= 0 || now.Sub(w.stranded) < m.policy.WaitForServer {
			return false
		}
		w.refuse <- ErrNoServers
		return true
	})
}

// need is how many tokens a request reserves: its prompt plus the guessed
// reply, never guessing more than the client's own cap.
func (m *Line) need(req Request) int {
	reply := m.policy.ReplyReserveTokens
	if req.MaxOutputTokens > 0 && req.MaxOutputTokens < reply {
		reply = req.MaxOutputTokens
	}
	return req.PromptTokens + reply
}

// budget is how many tokens of a server may be reserved.
func (m *Line) budget(s core.Server) int {
	return int(float64(s.CacheTokens) * (1 - m.policy.Headroom))
}

// wake asks run to look at the line again. It never blocks: one pending
// wake is enough, however many callers ask.
func (m *Line) wake() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// run is the one goroutine that hands out slots and talks to the ledger.
// Doing both in one place means ledger calls happen one at a time and in
// order, so an older list of slots can never overwrite a newer one.
func (m *Line) run() {
	defer close(m.stopped)
	again := time.NewTicker(recheck)
	defer again.Stop()
	var tick <-chan time.Time
	if m.ledger != nil {
		t := time.NewTicker(m.every)
		defer t.Stop()
		tick = t.C
		// Look at the ledger once before anything else, so that a
		// gateway that has just started already shows the slots that
		// others hold, such as those of the gateway it replaced.
		m.dispatch(true)
	}
	for {
		renew := false
		select {
		case <-m.done:
			return
		case <-m.kick:
		case <-again.C:
			// A slot that another gateway gives back is known only to
			// the ledger. A request held up by such a slot should not
			// wait for the next renewal to hear of it.
			renew = m.heldUpByOthers()
			// A gateway that serves from its own count does not see
			// the others' slots, and one lost answer from the ledger
			// is enough to put it there. It should not stay there
			// until the next renewal when the ledger is in fact fine.
			m.probe(true)
		case <-tick:
			// Time to renew this gateway's claim on its slots, and to
			// look at what the other gateways hold now.
			renew = true
			m.probe(false)
		}
		m.dispatch(renew)
	}
}

// heldUpByOthers reports whether somebody is waiting while other gateways
// hold slots, as far as this gateway knows.
func (m *Line) heldUpByOthers() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.alone && len(m.waiters) > 0 && len(m.others) > 0
}

// probe asks a ledger that could not be reached whether it is back. It
// does so on a goroutine of its own, because a ledger that hangs takes the
// whole ledgerTimeout to say nothing, and requests must not wait for that:
// while the line is alone, run grants slots without asking anybody.
//
// With justLost it asks only if the ledger has failed since the last
// probe. During a real outage that keeps the asking to once a renewal, and
// not ten times a second.
func (m *Line) probe(justLost bool) {
	m.mu.Lock()
	if !m.alone || m.probing || (justLost && !m.lostTouch) {
		m.mu.Unlock()
		return
	}
	m.probing, m.lostTouch = true, false
	held := m.heldList()
	m.mu.Unlock()

	m.probes.Add(1)
	go func() {
		defer m.probes.Done()
		ctx, cancel := context.WithTimeout(context.Background(), ledgerTimeout)
		others, _, err := m.ledger.Sync(ctx, m.id, held, nil)
		cancel()

		m.mu.Lock()
		m.probing = false
		if err == nil {
			m.log.Info("the shared slot ledger is back; it now has this gateway's slots again")
			// The list sent may be out of date by now, so run sends
			// the current one straight away.
			m.alone, m.others, m.unpublished = false, others, true
		}
		m.mu.Unlock()
		if err == nil {
			m.wake()
		}
	}()
}

// heldList is this gateway's slots in the form the ledger takes. The
// caller holds m.mu.
func (m *Line) heldList() []Held {
	held := make([]Held, 0, len(m.held))
	for _, h := range m.held {
		held = append(held, Held{ID: h.id, Server: h.server.ID, Tokens: h.reserved})
	}
	return held
}

// dispatch hands slots to waiting requests, in the order next gives, until
// the next one has no room. With renew it talks to the ledger even when
// nothing has changed.
func (m *Line) dispatch(renew bool) {
	servers, err := m.reg.Servers(context.Background())
	if err != nil {
		// Nobody can be placed without the list. The slots held are
		// still renewed below, and the next wake tries again.
		m.log.Warn("waiting line cannot list model servers", "error", err)
	} else {
		// Also when the list is empty and when nobody is waiting: the
		// line looks every recheck, so a server that was gone for
		// longer than that is noticed whatever else is going on.
		m.mu.Lock()
		m.forget(servers)
		m.judge(servers, time.Now())
		m.mu.Unlock()
	}
	refused := 0
	for {
		m.mu.Lock()
		var l *lease
		w, server := m.next(servers, time.Now())
		if w != nil {
			// Count the slot as taken at once, so that Snapshot never
			// shows this gateway's own waiters and slots out of step.
			// It is given to the caller only after the ledger agrees.
			m.waiters = slices.DeleteFunc(m.waiters, func(o *waiter) bool { return o == w })
			m.leases++
			l = &lease{
				line:     m,
				id:       LeaseID(fmt.Sprintf("%s-%d", m.id, m.leases)),
				server:   server,
				prompt:   w.req.PromptTokens,
				prefixes: w.req.Prefixes,
				reserved: w.need,
			}
		}
		if l == nil && !m.unpublished && !renew {
			m.mu.Unlock()
			return
		}
		// While the ledger is unreachable nobody is asked, or every
		// request would wait for a timeout. probe finds out when it is
		// back.
		ask := m.ledger != nil && !m.alone
		var held []Held
		var take *Take
		if ask {
			held = m.heldList()
			if l != nil {
				take = &Take{
					Held:       Held{ID: l.id, Server: server.ID, Tokens: l.reserved},
					SlotLimit:  server.Slots,
					TokenLimit: m.budget(server),
				}
			}
		}
		if l != nil {
			m.held[l.id] = l
		}
		m.unpublished = false
		m.mu.Unlock()

		granted := true
		var others map[core.ServerID]Usage
		if ask {
			ctx, cancel := context.WithTimeout(context.Background(), ledgerTimeout)
			others, granted, err = m.ledger.Sync(ctx, m.id, held, take)
			cancel()
		}

		m.mu.Lock()
		switch {
		case !ask:
		case err != nil:
			// The plan's rule for a Redis outage: keep serving from
			// this gateway's own slot counts.
			if !m.alone {
				m.log.Warn("cannot reach the shared slot ledger; serving from this gateway's own slot counts", "error", err)
				m.lostTouch = true
			}
			m.alone, m.others, granted = true, nil, true
		default:
			m.others = others
		}
		if l != nil {
			switch {
			case !granted:
				// Another gateway filled the server first. The waiter
				// goes back in line, and others now says why.
				delete(m.held, l.id)
				if !w.gone {
					m.waiters = append(m.waiters, w)
				}
				refused++
			case w.gone:
				// The caller gave up while the ledger was being asked.
				delete(m.held, l.id)
				m.unpublished = true
			default:
				m.turn++
				m.turns[w.req.Source.Name] = m.turn
				m.sent(w.req.Conversation, server.ID)
				l.granted = time.Now()
				w.grant <- l
			}
		}
		m.mu.Unlock()
		if refused == 2 {
			// The ledger keeps saying no to what this gateway thinks
			// fits. Wait for the next wake instead of asking in a loop.
			return
		}
		renew = false
	}
}

// usage is how full each server is: this gateway's own slots plus what the
// other gateways were last seen to hold. The caller holds m.mu.
func (m *Line) usage() map[core.ServerID]Usage {
	use := make(map[core.ServerID]Usage, len(m.others))
	for id, u := range m.others {
		use[id] = u
	}
	for _, l := range m.held {
		u := use[l.server.ID]
		u.Slots++
		u.Tokens += l.reserved
		use[l.server.ID] = u
	}
	return use
}

// Snapshot implements Admitter.
func (m *Line) Snapshot(ctx context.Context) (Snapshot, error) {
	servers, err := m.reg.Servers(ctx)
	if err != nil {
		return Snapshot{}, fmt.Errorf("admission: list servers: %w", err)
	}
	sort.Slice(servers, func(i, j int) bool { return servers[i].ID < servers[j].ID })

	m.mu.Lock()
	defer m.mu.Unlock()
	use := m.usage()
	now := time.Now()
	snap := Snapshot{
		Waiting:            len(m.waiters),
		Servers:            make([]ServerUsage, 0, len(servers)),
		Conversations:      make([]ConversationSeen, 0, len(m.seen)),
		ConversationsMoved: m.moved,
		Ledger:             LedgerReachable,
	}
	switch {
	case m.ledger == nil:
		snap.Ledger = LedgerNone
	case m.alone:
		snap.Ledger = LedgerUnreachable
	}
	for _, w := range m.waiters {
		snap.LongestWaitSeconds = max(snap.LongestWaitSeconds, now.Sub(w.joined).Seconds())
	}
	for id, s := range m.seen {
		if age := now.Sub(s.at); age <= rememberFor {
			snap.Conversations = append(snap.Conversations, ConversationSeen{ID: id, PromptTokens: s.prompt, SecondsSinceSeen: age.Seconds()})
		}
	}
	sort.Slice(snap.Conversations, func(i, j int) bool { return snap.Conversations[i].ID < snap.Conversations[j].ID })
	for _, s := range servers {
		snap.Servers = append(snap.Servers, ServerUsage{
			ID:             s.ID,
			Slots:          s.Slots,
			SlotsInUse:     use[s.ID].Slots,
			CacheTokens:    s.CacheTokens,
			TokensReserved: use[s.ID].Tokens,
		})
	}
	return snap, nil
}

// Close implements Admitter. It stops the goroutine that hands out slots.
// Slots still held are not released: in a ledger they run out by
// themselves, as they would if the gateway had crashed.
func (m *Line) Close() error {
	m.closing.Do(func() { close(m.done) })
	<-m.stopped
	m.probes.Wait()
	return nil
}

type lease struct {
	line     *Line
	id       LeaseID
	server   core.Server
	prompt   int
	prefixes []Prefix

	// Guarded by line.mu.
	reserved int
	released bool
	granted  time.Time // when the caller was given the lease
	read     bool      // the server is known to have read the prompt
}

func (l *lease) ID() LeaseID         { return l.id }
func (l *lease) Server() core.Server { return l.server }

// Grow only changes this gateway's own count, so it stays cheap enough to
// call for every piece of a reply. The ledger hears of the larger
// reservation the next time the line talks to it.
func (l *lease) Grow(outputTokens int) {
	l.line.mu.Lock()
	defer l.line.mu.Unlock()
	if l.released {
		return
	}
	l.remember()
	if extra := l.prompt + outputTokens - l.reserved; extra > 0 {
		l.reserved += extra
		l.line.unpublished = true
	}
}

// remember notes that the server has read this request's prompt, which it
// has once any of the reply exists. Only then, and not when the slot is
// granted: a server that is still reading a prompt cannot yet save another
// request the reading. The caller holds line.mu.
func (l *lease) remember() {
	if l.read {
		return
	}
	l.read = true
	held := l.line.caches[l.server.ID]
	if held == nil {
		held = newCache()
		l.line.caches[l.server.ID] = held
	}
	held.add(l.prefixes, l.server.CacheTokens)
}

func (l *lease) Release(result Result) {
	l.line.mu.Lock()
	if l.released {
		l.line.mu.Unlock()
		return
	}
	l.released = true
	if result.Outcome == Completed {
		// An unstreamed reply never calls Grow, so this is where its
		// prompt is noted. Only whole replies count towards how long
		// a slot is held: one that was cut short says little about
		// when the next slot comes free.
		l.remember()
		took := time.Since(l.granted).Seconds()
		if m := l.line; m.hold == 0 {
			m.hold = took
		} else {
			m.hold += holdWeight * (took - m.hold)
		}
	}
	delete(l.line.held, l.id)
	l.line.unpublished = true
	l.line.mu.Unlock()
	// The slot is free for this gateway from this moment. run tells the
	// ledger and gives the slot to whoever is next.
	l.line.wake()
}
