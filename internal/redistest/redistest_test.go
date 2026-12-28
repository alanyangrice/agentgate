package redistest

import (
	"context"
	"testing"

	"github.com/redis/go-redis/v9"
)

// The waiting line will take and release slots with Lua scripts, because a
// script runs as one step that nothing else can interleave with. This test
// proves that path works end to end against the Redis the tests are given.
func TestScriptTakesASlotAtMostOnce(t *testing.T) {
	c := Client(t)
	ctx := context.Background()

	// Take one unit of KEYS[1] if fewer than ARGV[1] are taken.
	take := redis.NewScript(`
		local used = tonumber(redis.call("GET", KEYS[1]) or "0")
		if used >= tonumber(ARGV[1]) then return 0 end
		redis.call("INCR", KEYS[1])
		return 1`)

	var granted int64
	for range 5 {
		got, err := take.Run(ctx, c, []string{"test:slots"}, 2).Int64()
		if err != nil {
			t.Fatal(err)
		}
		granted += got
	}
	if granted != 2 {
		t.Fatalf("five tries at a 2-slot server granted %d slots, want 2", granted)
	}
}
