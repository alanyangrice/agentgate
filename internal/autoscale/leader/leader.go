// Package leader lets one of several autoscalers act and keeps the others
// standing by.
//
// Two autoscalers that both start and stop servers would not break
// anything: each step is safe to repeat and both would ask for the same
// ones. But each remembers on its own how long the load has been quiet, so
// two can disagree for a while about whether a server may go, and one
// would drain what the other resumes. So one acts at a time.
//
// The one that acts holds a key in Redis that expires. It asks for the key
// again at every look. If it dies, the key runs out and another takes it.
// If Redis cannot be reached, nobody holds the key and nobody acts, so the
// servers stay as they are until Redis is back.
package leader

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// ID names one autoscaler process. It is a type of its own so that a
// server's or a gateway's name cannot be passed for it.
type ID string

// ParseID turns a name from a flag or the environment into an ID.
func ParseID(s string) (ID, error) {
	if s == "" {
		return "", errors.New("an autoscaler needs a name")
	}
	return ID(s), nil
}

// key is the one key every autoscaler asks for.
const key = "gateway:autoscaler:leader"

// Lease is one autoscaler's claim to be the one that acts.
type Lease struct {
	rdb *redis.Client
	id  ID
	ttl time.Duration
}

// New returns a lease for the autoscaler named id. A claim lasts ttl after
// it was last asked for, so ttl is how long the servers go without an
// autoscaler when the one that acts dies. It must be several times the gap
// between looks, or one slow look would lose the claim.
func New(rdb *redis.Client, id ID, ttl time.Duration) (*Lease, error) {
	if id == "" {
		return nil, errors.New("an autoscaler needs a name")
	}
	if ttl < time.Second {
		return nil, fmt.Errorf("a claim that lasts %v is too short to hold", ttl)
	}
	return &Lease{rdb: rdb, id: id, ttl: ttl}, nil
}

// holdScript takes the key if nobody holds it and keeps it if we do. It is
// one script so that no other autoscaler can take the key between the look
// and the claim.
var holdScript = redis.NewScript(`
local holder = redis.call('GET', KEYS[1])
if holder == false then
  redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
  return 1
end
if holder == ARGV[1] then
  redis.call('PEXPIRE', KEYS[1], ARGV[2])
  return 1
end
return 0
`)

// Hold asks to be the one that acts, or to stay it. Call it before every
// look. It is the same call both times, so a caller never has to remember
// whether it held the claim before.
//
// It returns the moment until which this autoscaler may act. The moment is
// counted from before Redis was asked, so a slow answer makes it earlier
// and never later than what Redis holds. A zero time means another
// autoscaler acts. An error means Redis did not answer, and then nobody
// may act on this call's word.
func (l *Lease) Hold(ctx context.Context) (time.Time, error) {
	asked := time.Now()
	// go-redis cannot send a named string type, so the name goes as a
	// plain string.
	won, err := holdScript.Run(ctx, l.rdb, []string{key}, string(l.id), l.ttl.Milliseconds()).Int()
	if err != nil {
		return time.Time{}, fmt.Errorf("ask Redis who acts: %w", err)
	}
	if won == 0 {
		return time.Time{}, nil
	}
	return asked.Add(l.ttl), nil
}

// releaseScript gives the key up only if we hold it. Without the check, an
// autoscaler whose claim had run out would delete the claim of the one
// that took over.
var releaseScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`)

// Release gives the claim up, so that another autoscaler takes over at its
// next look and does not wait for the claim to run out. Call it when
// shutting down. Releasing a claim that is not held does nothing.
func (l *Lease) Release(ctx context.Context) error {
	if err := releaseScript.Run(ctx, l.rdb, []string{key}, string(l.id)).Err(); err != nil {
		return fmt.Errorf("give up the claim: %w", err)
	}
	return nil
}

// Holder says which autoscaler acts now, and "" when none does. It is for
// the operator's view.
func (l *Lease) Holder(ctx context.Context) (ID, error) {
	name, err := l.rdb.Get(ctx, key).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("ask Redis who acts: %w", err)
	}
	return ID(name), nil
}
