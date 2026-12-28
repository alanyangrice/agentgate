package leader_test

import (
	"context"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/alanyangrice/agentgate/internal/autoscale/leader"
	"github.com/alanyangrice/agentgate/internal/redistest"
)

// short is a claim short enough to watch run out in a test.
const short = time.Second

func lease(t *testing.T, rdb *redis.Client, name string, ttl time.Duration) *leader.Lease {
	t.Helper()
	id, err := leader.ParseID(name)
	if err != nil {
		t.Fatal(err)
	}
	l, err := leader.New(rdb, id, ttl)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// hold asks once and says whether this autoscaler may act.
func hold(t *testing.T, l *leader.Lease) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	until, err := l.Hold(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return !until.IsZero()
}

func holder(t *testing.T, l *leader.Lease) leader.ID {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id, err := l.Holder(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestOnlyOneAutoscalerActsAtATime(t *testing.T) {
	rdb := redistest.ClientDB(t, 4)
	a, b := lease(t, rdb, "a", time.Minute), lease(t, rdb, "b", time.Minute)

	if !hold(t, a) {
		t.Fatal("the first autoscaler to ask was refused")
	}
	if hold(t, b) {
		t.Fatal("a second autoscaler was let in while the first holds the claim")
	}
	// Asking again changes nothing for either.
	if !hold(t, a) || hold(t, b) {
		t.Fatal("asking a second time changed who acts")
	}
	if got := holder(t, b); got != "a" {
		t.Errorf("the one that acts is %q, want a", got)
	}
}

func TestManyAskingAtOnceLetOneIn(t *testing.T) {
	rdb := redistest.ClientDB(t, 4)
	const n = 20
	won := make(chan bool, n)
	for i := range n {
		l := lease(t, rdb, string(rune('a'+i)), time.Minute)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			until, err := l.Hold(ctx)
			won <- err == nil && !until.IsZero()
		}()
	}
	winners := 0
	for range n {
		if <-won {
			winners++
		}
	}
	if winners != 1 {
		t.Errorf("%d of %d autoscalers were let in, want 1", winners, n)
	}
}

func TestAnAutoscalerThatDiesIsReplacedWhenItsClaimRunsOut(t *testing.T) {
	rdb := redistest.ClientDB(t, 4)
	dead, next := lease(t, rdb, "dead", short), lease(t, rdb, "next", short)
	if !hold(t, dead) {
		t.Fatal("the first autoscaler was refused")
	}
	// It never asks again. Until its claim runs out nobody else may act.
	if hold(t, next) {
		t.Fatal("the next autoscaler was let in before the claim ran out")
	}
	deadline := time.Now().Add(5 * short)
	for !hold(t, next) {
		if time.Now().After(deadline) {
			t.Fatalf("the next autoscaler was still refused %v after the other stopped asking", 5*short)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// The one that died comes back. It has to stand by now.
	if hold(t, dead) {
		t.Error("the autoscaler that lost its claim was let back in while another holds it")
	}
}

func TestAskingAgainKeepsTheClaimPastItsFirstEnd(t *testing.T) {
	rdb := redistest.ClientDB(t, 4)
	a, b := lease(t, rdb, "a", short), lease(t, rdb, "b", short)
	if !hold(t, a) {
		t.Fatal("the first autoscaler was refused")
	}
	// The other asks first in each round, so that it would take a claim
	// that had run out before the holder could take it again.
	for end := time.Now().Add(2 * short); time.Now().Before(end); time.Sleep(short / 5) {
		if hold(t, b) {
			t.Fatal("another autoscaler was let in while the first kept asking")
		}
		if !hold(t, a) {
			t.Fatal("an autoscaler that kept asking lost its claim")
		}
	}
}

func TestTheMomentToActUntilIsNeverLaterThanTheClaim(t *testing.T) {
	rdb := redistest.ClientDB(t, 4)
	a := lease(t, rdb, "a", 10*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	before := time.Now()
	until, err := a.Hold(ctx)
	if err != nil {
		t.Fatal(err)
	}
	left, err := rdb.PTTL(ctx, "gateway:autoscaler:leader").Result()
	if err != nil {
		t.Fatal(err)
	}
	if until.Before(before.Add(9 * time.Second)) {
		t.Errorf("may act for %v, want close to 10 s", until.Sub(before))
	}
	// What Redis still holds, counted from now, must reach at least as
	// far as the moment the caller was told.
	if runsOut := time.Now().Add(left); until.After(runsOut.Add(5 * time.Millisecond)) {
		t.Errorf("told it may act until %v after the claim in Redis runs out", until.Sub(runsOut))
	}
}

func TestGivingUpTheClaimLetsTheNextInAtOnce(t *testing.T) {
	rdb := redistest.ClientDB(t, 4)
	a, b := lease(t, rdb, "a", time.Minute), lease(t, rdb, "b", time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if !hold(t, a) {
		t.Fatal("the first autoscaler was refused")
	}
	// One that does not hold the claim cannot give it up for the other.
	if err := b.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if hold(t, b) {
		t.Fatal("an autoscaler that stood by took the claim away by giving up its own")
	}
	if err := a.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if got := holder(t, a); got != "" {
		t.Errorf("after the claim was given up, %q still acts", got)
	}
	if !hold(t, b) {
		t.Error("the next autoscaler was refused after the claim was given up")
	}
}

func TestWhenRedisCannotBeReachedNobodyMayAct(t *testing.T) {
	// A port nothing listens on.
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 200 * time.Millisecond})
	t.Cleanup(func() { _ = rdb.Close() })
	l := lease(t, rdb, "a", time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	until, err := l.Hold(ctx)
	if err == nil {
		t.Fatal("no error though Redis cannot be reached")
	}
	if !until.IsZero() {
		t.Errorf("told it may act until %v though Redis did not answer", until)
	}
}

func TestANameAndAClaimMustBeUsable(t *testing.T) {
	if _, err := leader.ParseID(""); err == nil {
		t.Error("an empty name was accepted")
	}
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	t.Cleanup(func() { _ = rdb.Close() })
	if _, err := leader.New(rdb, "a", 100*time.Millisecond); err == nil {
		t.Error("a claim of 100 ms was accepted")
	}
	if _, err := leader.New(rdb, "", time.Minute); err == nil {
		t.Error("a lease with no name was accepted")
	}
}
