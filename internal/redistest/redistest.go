// Package redistest gives tests a connection to a real Redis.
//
// Tests that need Redis call Client. It reads the address from REDIS_URL
// (for example redis://localhost:6379/0, which is what "make redis" starts).
// Without REDIS_URL the test is skipped, so "go test ./..." still works on
// a machine with no Redis. In CI a missing REDIS_URL fails the test, so the
// Redis tests can never be skipped there without anyone noticing.
package redistest

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// Client returns a client for the test Redis, emptied before the test runs.
// Tests that use it must not run in parallel with each other, because they
// share one database.
func Client(t *testing.T) *redis.Client {
	t.Helper()
	return ClientDB(t, -1)
}

// ClientDB is Client for one numbered database of the test Redis instead of
// the one REDIS_URL names. "go test ./..." runs packages at the same time,
// and emptying a database another package is using breaks its tests, so
// each package that keeps state in Redis takes a number of its own:
//
//	2  internal/admission/redisstore
//	3  test/failure
//	4  internal/autoscale/leader
func ClientDB(t *testing.T, db int) *redis.Client {
	t.Helper()
	url := os.Getenv("REDIS_URL")
	if url == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("REDIS_URL is not set in CI; the Redis tests must run there")
		}
		t.Skip("REDIS_URL is not set; start Redis with \"make redis\" and run \"make test-redis\"")
	}
	opts, err := redis.ParseURL(url)
	if err != nil {
		t.Fatalf("REDIS_URL: %v", err)
	}
	if db >= 0 {
		opts.DB = db
	}
	c := redis.NewClient(opts)
	t.Cleanup(func() { _ = c.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("cannot reach Redis at %s: %v", url, err)
	}
	return c
}
