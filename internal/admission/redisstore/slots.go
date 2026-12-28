// Package redisstore keeps the parts of the waiting line that outlive one
// gateway process in Redis: the slots each gateway holds, and the dead
// letters.
//
// The line of waiting requests is not here. A waiting request is an open
// connection to one gateway, so it stays in that gateway's memory
// (admission.Line). What Redis adds is a record of slots that every gateway
// can see and that cleans itself up when a gateway crashes.
package redisstore

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/core"
)

// callTimeout is the longest one Redis call may take. Redis on the same
// network answers in about a millisecond, so a call that takes this long
// means Redis is frozen or unreachable, and the gateway is better off
// serving from its own slot counts than waiting any longer.
const callTimeout = time.Second

// Connect returns a client for the Redis at url, set up to give up quickly.
// The waiting line treats Redis as optional: it serves from its own counts
// when a call fails and tries again by itself. So the client must fail
// fast and must not retry, or requests would wait while a dead Redis is
// retried.
func Connect(url string) (*redis.Client, error) {
	opts, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("redis url: %w", err)
	}
	opts.MaxRetries = -1
	opts.DialerRetries = 1
	opts.DialTimeout, opts.ReadTimeout, opts.WriteTimeout = callTimeout, callTimeout, callTimeout
	// Without this the client ignores a caller's deadline while it waits
	// for an answer, and a Redis that hangs holds the caller for as long
	// as the client's own timeouts.
	opts.ContextTimeoutEnabled = true
	return redis.NewClient(opts), nil
}

// slotsKey is a Redis hash with one field per gateway. The value is that
// gateway's whole list of slots and the time until which the list counts:
//
//	gw-3f9a1c  {"until_ms": 1798430000000, "held": [{"id": "gw-3f9a1c-7", "server": "fake-1", "tokens": 1280}]}
//
// To look at it: redis-cli HGETALL gateway:slots
const slotsKey = "gateway:slots"

// syncScript is the one step every gateway takes against Redis. Redis runs
// a script from start to end with nothing else in between, which is what
// makes "look at how full the server is, then take a slot" safe when two
// gateways try at the same moment.
//
// A gateway's slots are a lease: the list counts only until until_ms, and
// every call pushes that time forward. A gateway that crashes stops
// calling, its list goes out of date, and the next caller deletes it. The
// clock is Redis's own, so gateways with different clocks still agree.
//
// KEYS[1] the hash of gateways
// ARGV[1] this gateway's name
// ARGV[2] how long its list stays valid, in milliseconds
// ARGV[3] the slots it holds, as a JSON list
// ARGV[4] one more slot it wants, as JSON with the server's limits, or ""
var syncScript = redis.NewScript(`
local t = redis.call("TIME")
local now = t[1] * 1000 + math.floor(t[2] / 1000)
local ttl = tonumber(ARGV[2])
local held = cjson.decode(ARGV[3])

local function add(usage, lease)
  local u = usage[lease.server] or {slots = 0, tokens = 0}
  u.slots = u.slots + 1
  u.tokens = u.tokens + lease.tokens
  usage[lease.server] = u
end

-- What the other gateways hold, by server. Lists that are out of date
-- belong to gateways that stopped renewing: their slots are free.
local others = {}
local all = redis.call("HGETALL", KEYS[1])
for i = 1, #all, 2 do
  if all[i] ~= ARGV[1] then
    local entry = cjson.decode(all[i + 1])
    if entry.until_ms > now then
      for _, lease in ipairs(entry.held) do add(others, lease) end
    else
      redis.call("HDEL", KEYS[1], all[i])
    end
  end
end

-- Take one more slot only if the server has room, counting everyone.
local granted = false
if ARGV[4] ~= "" then
  local take = cjson.decode(ARGV[4])
  local slots, tokens = 0, 0
  if others[take.server] then
    slots, tokens = others[take.server].slots, others[take.server].tokens
  end
  for _, lease in ipairs(held) do
    if lease.server == take.server then
      slots = slots + 1
      tokens = tokens + lease.tokens
    end
  end
  if slots < take.slot_limit and tokens + take.tokens <= take.token_limit then
    granted = true
    held[#held + 1] = {id = take.id, server = take.server, tokens = take.tokens}
  end
end

redis.call("HSET", KEYS[1], ARGV[1], cjson.encode({until_ms = now + ttl, held = held}))
-- If every gateway is gone, Redis drops the whole hash by itself.
redis.call("PEXPIRE", KEYS[1], ttl)
return cjson.encode({granted = granted, others = others})
`)

// Slots is an admission.Ledger kept in Redis.
type Slots struct {
	rdb redis.Scripter
	ttl time.Duration
}

// NewSlots returns a ledger in rdb. A gateway that has not called Sync for
// ttl is taken to have crashed, and its slots are free again. So ttl is
// also how long a crashed gateway's slots stay held.
func NewSlots(rdb redis.Scripter, ttl time.Duration) *Slots {
	return &Slots{rdb: rdb, ttl: ttl}
}

// Sync implements admission.Ledger.
func (s *Slots) Sync(ctx context.Context, gateway admission.GatewayID, held []admission.Held, take *admission.Take) (map[core.ServerID]admission.Usage, bool, error) {
	if held == nil {
		held = []admission.Held{} // so the script gets [] and not null
	}
	list, err := json.Marshal(held)
	if err != nil {
		return nil, false, err
	}
	want := ""
	if take != nil {
		b, err := json.Marshal(take)
		if err != nil {
			return nil, false, err
		}
		want = string(b)
	}
	raw, err := syncScript.Run(ctx, s.rdb, []string{slotsKey}, string(gateway), s.ttl.Milliseconds(), string(list), want).Text()
	if err != nil {
		return nil, false, fmt.Errorf("redis slot ledger: %w", err)
	}
	var out struct {
		Granted bool                              `json:"granted"`
		Others  map[core.ServerID]admission.Usage `json:"others"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, false, fmt.Errorf("redis slot ledger: reading the script's answer %q: %w", raw, err)
	}
	return out.Others, out.Granted, nil
}
