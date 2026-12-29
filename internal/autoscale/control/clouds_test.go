package control_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale"
	"github.com/alanyangrice/agentgate/internal/autoscale/control"
	"github.com/alanyangrice/agentgate/internal/autoscale/leader"
	"github.com/alanyangrice/agentgate/internal/core"
	"github.com/alanyangrice/agentgate/internal/redistest"
	"github.com/alanyangrice/agentgate/internal/registry"
)

// These tests are about servers in two clouds: where one is started, what
// happens when a cloud has no machine to give or cannot be heard, and what
// the servers cost together.
//
// fake-1 stands in "azure" at $6 an hour and fake-2 in "aws" at $3. The
// dearer one comes first by name, so an autoscaler that went by the names
// would start it first and fail.

func twoClouds(cfg *autoscale.Config, place func(map[core.ServerID]core.CloudName)) {
	cfg.Clouds = map[core.CloudName]autoscale.Cloud{
		"aws":   {PricePerHour: 3, Startup: startupDelay},
		"azure": {PricePerHour: 6, Startup: startupDelay},
	}
	place(map[core.ServerID]core.CloudName{"fake-1": "azure", "fake-2": "aws"})
}

// full makes the cloud refuse every start, as a cloud does that has no
// GPU machine left. The returned function gives it machines again.
func full(t *testing.T, dir string, cloud core.CloudName) (again func()) {
	t.Helper()
	file := filepath.Join(dir, string(cloud)+".full")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return func() { _ = os.Remove(file) }
}

// attempt is one step of one look, with whether it worked.
type attempt struct {
	at   time.Time
	step string
	ok   bool
}

// watchSteps makes the autoscaler look until ok, and returns every step it
// asked for, failed ones included.
func watchSteps(t *testing.T, c *control.Controller, what string, limit time.Duration, ok func(control.Status) bool) []attempt {
	t.Helper()
	var out []attempt
	for deadline := time.Now().Add(limit); ; time.Sleep(look) {
		st := c.Step(context.Background(), time.Now())
		for _, s := range st.Steps {
			out = append(out, attempt{time.Now(), s.Step + " " + string(s.Server), s.Error == ""})
		}
		if ok(st) {
			return out
		}
		if time.Now().After(deadline) {
			t.Fatalf("gave up after %v waiting until %s; the last look was %+v", limit, what, st)
		}
	}
}

func names(steps []attempt) string {
	var out []string
	for _, s := range steps {
		if s.ok {
			out = append(out, s.step)
		} else {
			out = append(out, s.step+" (failed)")
		}
	}
	return strings.Join(out, ", ")
}

func TestTheFirstServerIsStartedInTheCheaperCloud(t *testing.T) {
	w := start(t, serverKey)
	twoClouds(&w.cfg, w.pool.InClouds)
	c := w.autoscaler(t, nil)
	reply := w.ask(t, "fix the parser")
	var last control.Status
	steps := watchSteps(t, c, "a server is ready", 10*time.Second, func(st control.Status) bool { last = st; return state(st, "fake-2") == "ready" })
	whole(t, reply, 10*time.Second)
	if got, want := names(steps), "start fake-2"; got != want {
		t.Errorf("the steps were %q, want %q: fake-2 is in the cheaper cloud", got, want)
	}
	for _, s := range last.Servers {
		if want := map[core.ServerID]core.CloudName{"fake-1": "azure", "fake-2": "aws"}[s.ID]; s.Cloud != want {
			t.Errorf("the autoscaler's page shows %s in %q, want %q", s.ID, s.Cloud, want)
		}
	}
}

// AWS has no GPU machine to give. The start there is refused, the next look
// starts a server in Azure, and the request that was waiting is answered.
// AWS is then left alone for the retry time and shown as closed.
func TestWhenTheCheaperCloudHasNoMachineTheServerIsStartedInTheOther(t *testing.T) {
	w := start(t, serverKey)
	twoClouds(&w.cfg, w.pool.InClouds)
	w.opt.Retry = time.Minute
	full(t, w.dir, "aws")
	c := w.autoscaler(t, nil)
	reply := w.ask(t, "fix the parser")
	var last control.Status
	steps := watchSteps(t, c, "a server is ready", 10*time.Second, func(st control.Status) bool { last = st; return state(st, "fake-1") == "ready" })
	whole(t, reply, 10*time.Second)
	if got, want := names(steps), "start fake-2 (failed), start fake-1"; got != want {
		t.Errorf("the steps were %q, want %q", got, want)
	}
	if len(last.Closed) != 1 || last.Closed[0].Cloud != "aws" || last.Closed[0].RetryInSeconds < 30 || last.Closed[0].RetryInSeconds > 60 {
		t.Errorf("the page shows the closed clouds %+v, want aws for most of a minute more", last.Closed)
	}
	if w.running(t) != 1 {
		t.Errorf("%d servers run, want the one in azure", w.running(t))
	}
}

// AWS had no machine, so the server runs in Azure, at nearly twice the
// price. When AWS has machines again a server is started there, the one in
// Azure is drained once the new one is ready, and requests are answered all
// the way through.
func TestOnceTheCheaperCloudHasMachinesAgainTheServerMovesBackThere(t *testing.T) {
	w := start(t, serverKey)
	twoClouds(&w.cfg, w.pool.InClouds)
	w.opt.ActiveFor, w.opt.Retry, w.opt.EmptyFor = time.Minute, 300*time.Millisecond, 200*time.Millisecond
	awsAgain := full(t, w.dir, "aws")
	c := w.autoscaler(t, nil)
	reply := w.ask(t, "fix the parser")
	watchSteps(t, c, "a server is ready in azure", 10*time.Second, func(st control.Status) bool { return state(st, "fake-1") == "ready" })
	whole(t, reply, 10*time.Second)

	awsAgain()
	steps := watchSteps(t, c, "the server in azure is stopped and one in aws is ready", 20*time.Second, func(st control.Status) bool {
		return state(st, "fake-1") == "stopped" && state(st, "fake-2") == "ready"
	})
	var worked []string
	for _, s := range steps {
		if s.ok {
			worked = append(worked, s.step)
		}
	}
	if got, want := strings.Join(worked, ", "), "start fake-2, drain fake-1, stop fake-1"; got != want {
		t.Errorf("the steps that worked were %q, want %q", got, want)
	}
	if w.running(t) != 1 {
		t.Errorf("%d servers run, want the one in aws", w.running(t))
	}
	whole(t, w.ask(t, "fix the parser again"), 10*time.Second)
}

// The cheap cloud refuses and the other serves the load. The cheap one is
// asked once, and then not again until its wait is over, and the wait after
// the second refusal is twice the first. With no wait set it would be asked
// at every look, to move the server back.
func TestACloudThatRefusedIsLeftAloneForLongerEachTime(t *testing.T) {
	w := start(t, serverKey)
	twoClouds(&w.cfg, w.pool.InClouds)
	w.opt.ActiveFor, w.opt.Retry = time.Minute, time.Second
	full(t, w.dir, "aws")
	c := w.autoscaler(t, nil)
	w.ask(t, "fix the parser")

	began := time.Now()
	steps := watchSteps(t, c, "3.6 seconds have passed", 6*time.Second, func(control.Status) bool { return time.Since(began) > 3600*time.Millisecond })
	// Tried at 0 s, again after 1 s, and again 2 s after that: three
	// times in 3.6 seconds. The server in azure is started once.
	var aws []time.Duration
	for _, s := range steps {
		switch {
		case s.step == "start fake-2" && !s.ok:
			aws = append(aws, s.at.Sub(began).Round(100*time.Millisecond))
		case s.step == "start fake-1" && s.ok && len(aws) == 1:
		default:
			t.Fatalf("the steps were %q, want refused starts in aws and one start in azure after the first", names(steps))
		}
	}
	if len(aws) != 3 {
		t.Fatalf("aws was asked at %v, want it asked three times in 3.6 s", aws)
	}
	if gap1, gap2 := aws[1]-aws[0], aws[2]-aws[1]; gap1 < time.Second || gap1 > 1500*time.Millisecond || gap2 < 2*time.Second || gap2 > 2500*time.Millisecond {
		t.Errorf("aws was asked at %v, want the second try a second after the first and the third two seconds after that", aws)
	}
}

// Both clouds refuse. Leaving both alone would serve nobody, so both are
// asked again at every look, and the server starts as soon as one of them
// has a machine: here the dear one, long before the cheap one's wait is
// over.
func TestWhenEveryCloudRefusesTheyAreAskedAgainAtEveryLook(t *testing.T) {
	w := start(t, serverKey)
	twoClouds(&w.cfg, w.pool.InClouds)
	w.opt.ActiveFor, w.opt.Retry = time.Minute, time.Minute
	full(t, w.dir, "aws")
	azureAgain := full(t, w.dir, "azure")
	c := w.autoscaler(t, nil)
	reply := w.ask(t, "fix the parser")
	refused := map[string]int{}
	var last control.Status
	watchSteps(t, c, "each cloud has refused three times", 10*time.Second, func(st control.Status) bool {
		last = st
		for _, s := range st.Steps {
			if strings.HasPrefix(s.Step, "start") && s.Error != "" {
				refused[string(s.Server)]++
			}
		}
		return refused["fake-1"] >= 3 && refused["fake-2"] >= 3
	})
	// The tries made for want of another cloud do not count against a
	// cloud: each is still left alone for the first wait and no longer.
	// Counted, three refusals would make four minutes.
	for _, cloud := range last.Closed {
		if cloud.RetryInSeconds > w.opt.Retry.Seconds() {
			t.Errorf("after %d refusals %s is left alone for another %.0f s, want no more than the first wait of %v", refused["fake-1"], cloud.Cloud, cloud.RetryInSeconds, w.opt.Retry)
		}
	}
	if len(last.Closed) != 2 {
		t.Errorf("the look shows %+v as left alone, want both clouds", last.Closed)
	}
	azureAgain()
	until(t, c, "the server in azure is ready", 10*time.Second, ready("fake-1"))
	whole(t, reply, 10*time.Second)
}

// The cheap cloud has no machine, so the one server runs in the dear cloud,
// and then no gateway hears it any more. The dear cloud is left alone for
// that, and the cheap one already was. With no server on and nowhere else
// to go, the clouds are tried all the same, in turn: the cheap one refuses
// again, and a look or two later the replacement is started in the dear
// cloud. The agent is not kept waiting for the minute a cloud is left
// alone.
func TestALostServerIsReplacedInItsOwnCloudWhenTheOtherHasNoMachine(t *testing.T) {
	w := start(t, serverKey)
	twoClouds(&w.cfg, w.pool.InClouds)
	w.opt.ActiveFor, w.opt.StartTimeout, w.opt.LostAfter, w.opt.Retry = time.Minute, 30*time.Second, 500*time.Millisecond, time.Minute
	full(t, w.dir, "aws")
	f := newFront(t, w.gateway.URL)
	c := w.autoscaler(t, nil, f.URL)
	reply := w.ask(t, "fix the parser")
	until(t, c, "the server in azure is ready", 10*time.Second, ready("fake-1"))
	whole(t, reply, 10*time.Second)
	first := process(t, w.pool, "fake-1")

	f.mode.Store(justStarted) // the gateway answers and lists no server
	lost := time.Now()
	var last control.Status
	steps := watchSteps(t, c, "a new server runs in azure", 10*time.Second, func(st control.Status) bool {
		last = st
		now := process(t, w.pool, "fake-1")
		return now != 0 && now != first
	})
	// The cheap cloud is asked again first, since it failed longest ago,
	// and refuses. Nothing else may happen between the stop and the start.
	got := names(steps)
	between := strings.TrimSuffix(strings.TrimPrefix(got, "stop a server no gateway hears fake-1, "), "start fake-1")
	if len(between) == len(got) || strings.ReplaceAll(between, "start fake-2 (failed), ", "") != "" {
		t.Errorf("the steps were %q, want the lost server stopped, then only refused starts in aws, then a start of fake-1", got)
	}
	if took := time.Since(lost); took > 3*time.Second {
		t.Errorf("the replacement was started %v after the server was lost, want it within a few looks of the %v a lost server is given", took.Round(time.Millisecond), w.opt.LostAfter)
	}
	if len(last.Closed) != 2 {
		t.Errorf("the look shows %+v as left alone, want both clouds: they were tried only for want of another", last.Closed)
	}
}

// Both clouds are healthy and the one server, in the cheap cloud, hangs: it
// runs, answers nothing, and takes a second to stop because it has to be
// killed. That uses up the look, so the start of its replacement in the
// other cloud is not made in that look. A start that was never made says
// nothing against the cloud it was meant for: the other cloud is not left
// alone, and the next look starts the replacement there.
func TestAStartThatWasNeverMadeDoesNotCountAgainstItsCloud(t *testing.T) {
	w := start(t, serverKey)
	twoClouds(&w.cfg, w.pool.InClouds)
	w.opt.ActiveFor, w.opt.StartTimeout, w.opt.LostAfter, w.opt.Retry = time.Minute, 30*time.Second, 300*time.Millisecond, time.Minute
	f := newFront(t, w.gateway.URL)
	c := w.autoscaler(t, nil, f.URL)
	reply := w.ask(t, "fix the parser")
	until(t, c, "the server in aws is ready", 10*time.Second, ready("fake-2"))
	whole(t, reply, 10*time.Second)
	hung := process(t, w.pool, "fake-2")
	if hung == 0 {
		t.Fatal("the server in aws has no process to freeze")
	}
	if err := syscall.Kill(hung, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	f.mode.Store(justStarted) // the gateway answers and lists no server

	// Each look is given less time than stopping the hung server takes.
	var steps []string
	var last control.Status
	for deadline := time.Now().Add(15 * time.Second); process(t, w.pool, "fake-1") == 0; time.Sleep(look) {
		if time.Now().After(deadline) {
			t.Fatalf("no server was started in azure; the steps were %q and the last look was %+v", steps, last)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		last = c.Step(ctx, time.Now())
		cancel()
		for _, s := range last.Steps {
			step := s.Step + " " + string(s.Server)
			if s.Error != "" {
				step += " (" + s.Error + ")"
			}
			steps = append(steps, step)
		}
	}
	want := []string{"stop a server no gateway hears fake-2", "start fake-1 (context deadline exceeded)", "start fake-1"}
	if !slices.Equal(steps, want) {
		t.Errorf("the steps were %q, want %q", steps, want)
	}
	if len(last.Closed) != 1 || last.Closed[0].Cloud != "aws" {
		t.Errorf("the look shows %+v as left alone, want aws only: azure was never asked and never refused", last.Closed)
	}
}

// A cloud opens again once its wait is over, and a server that becomes
// ready there ends the count: the next refusal is waited for as a first.
func TestACloudIsUsedAgainOnceItHasMachines(t *testing.T) {
	w := start(t, serverKey)
	twoClouds(&w.cfg, w.pool.InClouds)
	w.opt.ActiveFor, w.opt.Retry = time.Minute, 400*time.Millisecond
	awsAgain := full(t, w.dir, "aws")
	full(t, w.dir, "azure")
	c := w.autoscaler(t, nil)
	reply := w.ask(t, "fix the parser")
	// Refused twice, so aws is now left alone for 0.8 s and would next be
	// left alone for 1.6 s.
	refused := 0
	watchSteps(t, c, "aws has refused twice", 5*time.Second, func(st control.Status) bool {
		for _, s := range st.Steps {
			if s.Server == "fake-2" && s.Error != "" {
				refused++
			}
		}
		return refused == 2
	})
	awsAgain()
	steps := watchSteps(t, c, "a server is ready in aws", 10*time.Second, func(st control.Status) bool { return state(st, "fake-2") == "ready" })
	whole(t, reply, 10*time.Second)
	if n := len(steps); n == 0 || steps[n-1].step != "start fake-2" || !steps[n-1].ok {
		t.Errorf("the steps were %q, want them to end with fake-2 started", names(steps))
	}

	// The server dies and aws is out of machines again. The agent is
	// still active, so a start is asked for and refused.
	full(t, w.dir, "aws")
	if err := w.pool.Stop("fake-2"); err != nil {
		t.Fatal(err)
	}
	var last control.Status
	watchSteps(t, c, "aws refuses again", 5*time.Second, func(st control.Status) bool {
		last = st
		return len(st.Steps) > 0 && st.Steps[0].Server == "fake-2" && st.Steps[0].Error != ""
	})
	for _, closed := range last.Closed {
		if closed.Cloud == "aws" && closed.RetryInSeconds > 0.4 {
			t.Errorf("after aws had given a server that became ready, its next refusal closes it for %.1f s, want the first wait of 0.4 s", closed.RetryInSeconds)
		}
	}
}

// A server was serving and no gateway lists it any more, though every
// gateway answers: its cloud is cut off. It is stopped after the short
// limit for a lost server, long before the limit on a start, and since the
// agent is still active another is started, in the other cloud.
func TestAServerNoGatewayHearsIsStoppedSoonAndReplacedInTheOtherCloud(t *testing.T) {
	w := start(t, serverKey)
	twoClouds(&w.cfg, w.pool.InClouds)
	w.opt.ActiveFor, w.opt.StartTimeout, w.opt.LostAfter, w.opt.Retry = time.Minute, 30*time.Second, 500*time.Millisecond, time.Minute
	f := newFront(t, w.gateway.URL)
	c := w.autoscaler(t, nil, f.URL)
	reply := w.ask(t, "fix the parser")
	until(t, c, "the server in aws is ready", 10*time.Second, ready("fake-2"))
	whole(t, reply, 10*time.Second)

	f.mode.Store(justStarted) // the gateway answers and lists no server
	lost := time.Now()
	steps := watchSteps(t, c, "a server is started in azure", 10*time.Second, func(st control.Status) bool {
		return process(t, w.pool, "fake-1") != 0
	})
	took := time.Since(lost)
	if got, want := names(steps), "stop a server no gateway hears fake-2, start fake-1"; got != want {
		t.Errorf("the steps were %q, want %q", got, want)
	}
	if took < w.opt.LostAfter || took > 5*time.Second {
		t.Errorf("the lost server was replaced after %v, want no sooner than %v and long before the %v a start is given", took.Round(time.Millisecond), w.opt.LostAfter, w.opt.StartTimeout)
	}
	if process(t, w.pool, "fake-2") != 0 {
		t.Error("the lost server still runs")
	}
}

// A server that had served is given less time to be heard again than a
// start is given, never more. Where a start is given one second, a lost
// server is not left running, and its agent waiting, for the minute that
// -lost-after says.
func TestALostServerIsGivenNoLongerThanAStart(t *testing.T) {
	w := start(t, serverKey)
	w.opt.ActiveFor, w.opt.StartTimeout, w.opt.LostAfter = time.Minute, time.Second, time.Minute
	f := newFront(t, w.gateway.URL)
	c := w.autoscaler(t, nil, f.URL)
	reply := w.ask(t, "fix the parser")
	until(t, c, "the server is ready", 10*time.Second, ready("fake-1"))
	whole(t, reply, 10*time.Second)
	first := process(t, w.pool, "fake-1")

	f.mode.Store(justStarted) // the gateway answers and lists no server
	lost := time.Now()
	watchSteps(t, c, "the lost server has been started again", 10*time.Second, func(control.Status) bool {
		now := process(t, w.pool, "fake-1")
		return now != 0 && now != first
	})
	if took := time.Since(lost); took < w.opt.StartTimeout {
		t.Errorf("the lost server was started again after %v, want it given the %v a start is given", took.Round(time.Millisecond), w.opt.StartTimeout)
	}
}

// With one cloud a lost server cannot be replaced anywhere else. It was
// serving, so its cloud does work: it is stopped and started again in the
// same look, and the agent does not wait out the time a cloud is left
// alone.
func TestWithOneCloudALostServerIsStartedAgainAtOnce(t *testing.T) {
	w := start(t, serverKey)
	w.opt.ActiveFor, w.opt.StartTimeout, w.opt.LostAfter, w.opt.Retry = time.Minute, 30*time.Second, 500*time.Millisecond, time.Minute
	f := newFront(t, w.gateway.URL)
	c := w.autoscaler(t, nil, f.URL)
	reply := w.ask(t, "fix the parser")
	until(t, c, "the server is ready", 10*time.Second, ready("fake-1"))
	whole(t, reply, 10*time.Second)
	first := process(t, w.pool, "fake-1")

	f.mode.Store(justStarted) // the gateway answers and lists no server
	steps := watchSteps(t, c, "the lost server has been stopped", 10*time.Second, func(st control.Status) bool {
		for _, s := range st.Steps {
			if s.Step == "stop a server no gateway hears" {
				return true
			}
		}
		return false
	})
	if got, want := names(steps), "stop a server no gateway hears fake-1, start fake-1"; got != want {
		t.Errorf("the steps were %q, want %q, both in one look", got, want)
	}
	if now := process(t, w.pool, "fake-1"); now == 0 || now == first {
		t.Errorf("the server's process was %d and is %d, want a new one running", first, now)
	}
}

// A gateway that was just started lists no server for a moment. A server
// that goes unlisted for less than the limit for a lost server is left on.
func TestAServerUnlistedForAMomentIsNotTakenForLost(t *testing.T) {
	w, f, c := served(t, func(w *world) { w.opt.LostAfter = 2 * time.Second })
	before := process(t, w.pool, "fake-1")
	f.mode.Store(justStarted)
	end := time.Now().Add(700 * time.Millisecond)
	until(t, c, "0.7 seconds unlisted", 3*time.Second, func(control.Status) bool { return time.Now().After(end) })
	f.mode.Store(passOn)
	end = time.Now().Add(2500 * time.Millisecond)
	steps := until(t, c, "2.5 seconds listed again", 5*time.Second, func(control.Status) bool { return time.Now().After(end) })
	if now := process(t, w.pool, "fake-1"); now != before || len(steps) != 0 {
		t.Errorf("the server's process went from %d to %d with the steps %v, want it left alone", before, now, steps)
	}
}

// A server that never became ready is not "lost": it gets the whole limit
// on a start, however short the limit for a lost server is.
func TestAServerStillStartingIsGivenTheStartLimitNotTheShortOne(t *testing.T) {
	w := start(t, "wrong-key") // the servers run and the gateway never lists them
	w.opt.StartTimeout, w.opt.LostAfter = 1500*time.Millisecond, 100*time.Millisecond
	c := w.autoscaler(t, nil)
	w.ask(t, "fix the parser")
	began := time.Now()
	steps := watchSteps(t, c, "the server is given up on", 10*time.Second, func(st control.Status) bool {
		return len(st.Steps) > 0 && strings.HasPrefix(st.Steps[0].Step, "stop ")
	})
	if took := time.Since(began); took < w.opt.StartTimeout || !strings.Contains(names(steps), "stop a server that did not start fake-1") {
		t.Errorf("the steps were %q after %v, want the server given the whole %v and then stopped as one that did not start", names(steps), took.Round(time.Millisecond), w.opt.StartTimeout)
	}
}

// A server that does not start closes its cloud too, so the next try is in
// the other one.
func TestAServerThatNeverBecomesReadyIsReplacedInTheOtherCloud(t *testing.T) {
	w := start(t, "wrong-key")
	twoClouds(&w.cfg, w.pool.InClouds)
	w.opt.StartTimeout, w.opt.Retry = time.Second, time.Minute
	c := w.autoscaler(t, nil)
	w.ask(t, "fix the parser")
	steps := watchSteps(t, c, "a server is started in azure", 10*time.Second, func(control.Status) bool { return process(t, w.pool, "fake-1") != 0 })
	if got, want := names(steps), "start fake-2, stop a server that did not start fake-2, start fake-1"; got != want {
		t.Errorf("the steps were %q, want %q", got, want)
	}
}

// With one cloud there is no other to try, so a server that never becomes
// ready is stopped and tried again in the same look, as it was before there
// were clouds. Leaving the only cloud alone would serve nobody meanwhile.
func TestWithOneCloudAServerThatNeverBecomesReadyIsTriedAgainAtOnce(t *testing.T) {
	w := start(t, "wrong-key")
	w.opt.StartTimeout, w.opt.Retry = time.Second, time.Minute
	c := w.autoscaler(t, nil)
	w.ask(t, "fix the parser")
	var last control.Status
	steps := watchSteps(t, c, "the server that did not start has been stopped", 10*time.Second, func(st control.Status) bool {
		last = st
		for _, s := range st.Steps {
			if s.Step == "stop a server that did not start" {
				return true
			}
		}
		return false
	})
	if got, want := names(steps), "start fake-1, stop a server that did not start fake-1, start fake-1"; got != want {
		t.Errorf("the steps were %q, want %q, the last two in one look", got, want)
	}
	if len(last.Closed) != 0 {
		t.Errorf("the look shows clouds left alone, %+v, want none: there is only one", last.Closed)
	}
}

// The same when the only cloud refuses a start: it is asked again at the
// next look, and a server starts as soon as it has a machine.
func TestWithOneCloudARefusedStartIsAskedAgainAtTheNextLook(t *testing.T) {
	w := start(t, serverKey)
	w.opt.Retry = time.Minute
	w.cfg.Clouds = map[core.CloudName]autoscale.Cloud{"aws": {PricePerHour: 3, Startup: startupDelay}}
	w.pool.InClouds(map[core.ServerID]core.CloudName{"fake-1": "aws", "fake-2": "aws"})
	again := full(t, w.dir, "aws")
	c := w.autoscaler(t, nil)
	reply := w.ask(t, "fix the parser")
	refused := 0
	watchSteps(t, c, "the start has been refused twice", 10*time.Second, func(st control.Status) bool {
		for _, s := range st.Steps {
			if s.Step == "start" && s.Error != "" {
				refused++
			}
		}
		return refused >= 2
	})
	again()
	until(t, c, "the server is ready", 10*time.Second, ready("fake-1"))
	whole(t, reply, 10*time.Second)
}

// A server in a cloud that is cut off never gets in touch with a gateway,
// and turns itself off when it has heard from none for a while. If that
// happens before the limit on a start, the autoscaler finds the server gone
// without having stopped it. That counts against the cloud like a start
// that timed out, or every replacement would be started there again.
func TestAServerThatGoesAwayBeforeAnyGatewayListedItIsReplacedInTheOtherCloud(t *testing.T) {
	b := newBench(t)
	twoClouds(&b.cfg, b.pool.InClouds)
	b.opt.Retry = time.Minute
	c := b.controller(t, nil, canned(t, oneAgent()))
	if st := c.Step(context.Background(), time.Now()); len(st.Steps) != 1 || st.Steps[0].Server != "fake-2" || st.Steps[0].Error != "" {
		t.Fatalf("the first look took the steps %+v, want fake-2 started in aws", st.Steps)
	}
	c.Step(context.Background(), time.Now())
	if err := b.pool.Stop("fake-2"); err != nil { // the server turns itself off
		t.Fatal(err)
	}
	st := c.Step(context.Background(), time.Now())
	if len(st.Steps) != 1 || st.Steps[0].Step != "start" || st.Steps[0].Server != "fake-1" {
		t.Errorf("after the server in aws went away the steps were %+v, want one start of fake-1, in azure", st.Steps)
	}
	if len(st.Closed) != 1 || st.Closed[0].Cloud != "aws" || st.Closed[0].RetryInSeconds < 50 {
		t.Errorf("the clouds left alone are %+v, want aws for about a minute", st.Closed)
	}
}

// A server that dies while it is serving says nothing against its cloud.
// It is started again at the next look, in the same cloud.
func TestAServerThatDiesWhileServingIsStartedAgainAtOnce(t *testing.T) {
	b := newBench(t)
	twoClouds(&b.cfg, b.pool.InClouds)
	b.opt.Retry = time.Minute
	b.start(t, "fake-2")
	c := b.controller(t, nil, canned(t, oneAgent(), listed("fake-2", anyServer(t), registry.Serving, 0)))
	if st := c.Step(context.Background(), time.Now()); len(st.Steps) != 0 || state(st, "fake-2") != "ready" {
		t.Fatalf("with one server serving the look shows %+v and took the steps %+v, want fake-2 ready and no step", st.Servers, st.Steps)
	}
	if err := b.pool.Stop("fake-2"); err != nil { // the server dies
		t.Fatal(err)
	}
	st := c.Step(context.Background(), time.Now())
	if len(st.Steps) != 1 || st.Steps[0].Step != "start" || st.Steps[0].Server != "fake-2" || st.Steps[0].Error != "" {
		t.Errorf("after the serving server died the steps were %+v, want it started again", st.Steps)
	}
	if len(st.Closed) != 0 {
		t.Errorf("the clouds left alone are %+v, want none", st.Closed)
	}
}

// A server the autoscaler stopped itself before any gateway listed it, here
// because the money ran out, did not go away by itself. Its cloud is not
// left alone for it.
func TestAServerTheAutoscalerStoppedBeforeItWasReadyDoesNotCountAgainstItsCloud(t *testing.T) {
	b := newBench(t)
	dollarASecond(b)
	b.cfg.SpendingCap, b.opt.Retry = 2, time.Minute
	c := b.controller(t, nil, canned(t, oneAgent()))
	t0 := time.Now()
	if st := c.Step(context.Background(), t0); len(st.Steps) != 1 || st.Steps[0].Server != "fake-2" || st.Steps[0].Error != "" {
		t.Fatalf("the first look took the steps %+v, want fake-2 started in aws", st.Steps)
	}
	if st := c.Step(context.Background(), t0.Add(3*time.Second)); len(st.Steps) != 1 || st.Steps[0].Step != "stop" || st.Steps[0].Error != "" {
		t.Fatalf("with $3 spent of $2 the steps were %+v, want fake-2 stopped", st.Steps)
	}
	if st := c.Step(context.Background(), t0.Add(4*time.Second)); len(st.Closed) != 0 {
		t.Errorf("the clouds left alone are %+v, want none: the autoscaler stopped that server itself", st.Closed)
	}
}

// The rule is told how long the next start is expected to take. That is
// the startup time of the cloud the start would go to.
func TestTheStartupTimeGivenIsThatOfTheCloudTheNextStartGoesTo(t *testing.T) {
	b := newBench(t)
	twoClouds(&b.cfg, b.pool.InClouds)
	b.cfg.Clouds["aws"] = autoscale.Cloud{PricePerHour: 3, Startup: 7 * time.Second}
	b.cfg.Clouds["azure"] = autoscale.Cloud{PricePerHour: 6, Startup: 11 * time.Second}
	b.opt.Retry = time.Minute
	full(t, b.dir, "aws")
	c := b.controller(t, nil, canned(t, oneAgent()))
	// The first look expects to start a server in aws, and is refused.
	if st := c.Step(context.Background(), time.Now()); st.StartupSeconds != 7 || len(st.Steps) != 1 || st.Steps[0].Error == "" {
		t.Fatalf("with both clouds open the startup time given is %v s and the steps are %+v, want the 7 s of aws and one refused start", st.StartupSeconds, st.Steps)
	}
	// The second knows aws is closed, so the next start is one in azure.
	if st := c.Step(context.Background(), time.Now()); st.StartupSeconds != 11 {
		t.Errorf("with aws closed the startup time given is %v s, want the 11 s of azure", st.StartupSeconds)
	}
}

// ---- the bill ----

// dollarASecond prices a server in aws at a dollar a second and one in
// azure at two.
func dollarASecond(b *bench) {
	twoClouds(&b.cfg, b.pool.InClouds)
	b.cfg.Clouds["aws"] = autoscale.Cloud{PricePerHour: 3600}
	b.cfg.Clouds["azure"] = autoscale.Cloud{PricePerHour: 7200}
}

func bothServing(t *testing.T) string {
	return canned(t, oneAgent(), listed("fake-1", anyServer(t), registry.Serving, 0), listed("fake-2", anyServer(t), registry.Serving, 0))
}

// Each server is charged at the price of its own cloud, and one bill adds
// them up.
func TestOneBillAddsUpWhatTheServersOfBothCloudsCost(t *testing.T) {
	b := newBench(t)
	dollarASecond(b)
	b.start(t, "fake-1", "fake-2")
	c := b.controller(t, nil, bothServing(t))
	t0 := time.Now()
	c.Step(context.Background(), t0)
	if st := c.Step(context.Background(), t0.Add(10*time.Second)); st.Spent < 29.9 || st.Spent > 30.1 {
		t.Errorf("after 10 s with one server at $1 a second and one at $2, $%.2f is spent, want $30", st.Spent)
	}
}

// The bill is kept in a file. An autoscaler that is started again carries
// on from what was spent before, and it also charges the time nobody was
// looking, because the servers it finds running were running then too.
func TestTheBillSurvivesARestartOfTheAutoscaler(t *testing.T) {
	b := newBench(t)
	dollarASecond(b)
	b.opt.BillFile = filepath.Join(b.dir, "bill")
	b.start(t, "fake-2") // aws: a dollar a second
	gateway := canned(t, oneAgent(), listed("fake-2", anyServer(t), registry.Serving, 0))
	t0 := time.Now()
	first := b.controller(t, nil, gateway)
	first.Step(context.Background(), t0)
	if st := first.Step(context.Background(), t0.Add(5*time.Second)); st.Spent < 4.9 || st.Spent > 5.1 {
		t.Fatalf("after 5 s, $%.2f is spent, want $5", st.Spent)
	}

	// The autoscaler is gone for 20 seconds. The server runs on.
	second := b.controller(t, nil, gateway)
	if st := second.Step(context.Background(), t0.Add(25*time.Second)); st.Spent < 24.9 || st.Spent > 25.1 {
		t.Errorf("a new autoscaler's first look, 20 s later, shows $%.2f spent; want the $5 from before and $20 for the time between", st.Spent)
	}
	if st := second.Step(context.Background(), t0.Add(26*time.Second)); st.Spent < 25.9 || st.Spent > 26.1 {
		t.Errorf("a second later $%.2f is spent, want $26", st.Spent)
	}
}

// The spending cap holds across a restart: an autoscaler started after the
// cap was reached stops every server at its first look.
func TestTheSpendingCapHoldsAcrossARestart(t *testing.T) {
	b := newBench(t)
	dollarASecond(b)
	b.cfg.SpendingCap = 10
	b.opt.BillFile = filepath.Join(b.dir, "bill")
	b.start(t, "fake-2")
	gateway := canned(t, oneAgent(), listed("fake-2", anyServer(t), registry.Serving, 0))
	t0 := time.Now()
	first := b.controller(t, nil, gateway)
	first.Step(context.Background(), t0)
	if st := first.Step(context.Background(), t0.Add(8*time.Second)); st.Reason == autoscale.CapReached.String() {
		t.Fatalf("the cap of $10 was reached at $%.2f", st.Spent)
	}
	second := b.controller(t, nil, gateway)
	st := second.Step(context.Background(), t0.Add(11*time.Second))
	if st.Reason != autoscale.CapReached.String() || st.Want != 0 {
		t.Errorf("a new autoscaler with $%.2f spent of a $10 cap decided %q and wants %d servers, want the cap reached and none", st.Spent, st.Reason, st.Want)
	}
}

// Two autoscalers share one bill file. Whichever is in charge adds to it,
// so time is charged once: not twice, and not left out while they change
// over.
func TestTwoAutoscalersThatTakeTurnsChargeEachSecondOnce(t *testing.T) {
	b := newBench(t)
	dollarASecond(b)
	b.opt.BillFile = filepath.Join(b.dir, "bill")
	b.start(t, "fake-2")
	gateway := canned(t, oneAgent(), listed("fake-2", anyServer(t), registry.Serving, 0))
	one, two := b.controller(t, nil, gateway), b.controller(t, nil, gateway)
	t0 := time.Now()
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	one.Step(context.Background(), at(0))
	one.Step(context.Background(), at(3))
	two.Step(context.Background(), at(4))
	two.Step(context.Background(), at(9))
	if st := one.Step(context.Background(), at(10)); st.Spent < 9.9 || st.Spent > 10.1 {
		t.Errorf("after 10 s shared between two autoscalers, $%.2f is spent, want $10", st.Spent)
	}
}

// With no bill file each autoscaler keeps a bill of its own, in memory.
// While another autoscaler holds the claim, that one counts what the
// servers cost. The one standing by must not add the same time to its own
// bill when it gets the claim back, or the spending cap would be reached
// early. (With a bill file there is one bill, and the test above this one
// holds it to charging each second once.)
func TestTheTimeSpentStandingByIsNotBilledWhenTheClaimComesBack(t *testing.T) {
	rdb := redistest.ClientDB(t, 5)
	claim := func(name string) *leader.Lease {
		id, err := leader.ParseID(name)
		if err != nil {
			t.Fatal(err)
		}
		lease, err := leader.New(rdb, id, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		return lease
	}
	one, two := claim("one"), claim("two")
	b := newBench(t)
	b.cfg.PricePerHour = 3600 // a dollar a second for each server
	b.start(t, "fake-1")
	c := b.controller(t, one, canned(t, oneAgent(), listed("fake-1", anyServer(t), registry.Serving, 0)))

	ctx := context.Background()
	end := time.Now().Add(500 * time.Millisecond)
	var before control.Status
	until(t, c, "the first has been in charge for half a second", 3*time.Second, func(st control.Status) bool { before = st; return time.Now().After(end) })
	if !before.Acting || before.Spent < 0.3 || before.Spent > 2 {
		t.Fatalf("after half a second in charge with one server on, acting=%v and $%.2f is spent; want about $0.50", before.Acting, before.Spent)
	}

	// The other is in charge for three seconds: three dollars, on its bill.
	if err := one.Release(ctx); err != nil {
		t.Fatal(err)
	}
	for away := time.Now().Add(3 * time.Second); time.Now().Before(away); time.Sleep(look) {
		if until, err := two.Hold(ctx); err != nil || until.IsZero() {
			t.Fatalf("the second could not hold the claim: %v", err)
		}
		if st := c.Step(ctx, time.Now()); st.Acting {
			t.Fatal("the first acted while the second held the claim")
		}
	}
	if err := two.Release(ctx); err != nil {
		t.Fatal(err)
	}
	var after control.Status
	until(t, c, "the first is in charge again", 3*time.Second, func(st control.Status) bool { after = st; return st.Acting })
	if added := after.Spent - before.Spent; added > 1 {
		t.Fatalf("$%.2f was spent before the first stood by and $%.2f at its first look back; the three seconds the other was in charge must not be on its bill", before.Spent, after.Spent)
	}
}

// A bill that cannot be understood stops the autoscaler from acting: with
// no bill there is no telling whether the cap was reached. It says so, and
// it changes nothing until the file is put right or removed.
func TestWithABillItCannotReadTheAutoscalerChangesNothing(t *testing.T) {
	b := newBench(t)
	dollarASecond(b)
	b.opt.BillFile = filepath.Join(b.dir, "bill")
	if err := os.WriteFile(b.opt.BillFile, []byte("not a bill"), 0o644); err != nil {
		t.Fatal(err)
	}
	b.start(t, "fake-2")
	c := b.controller(t, nil, canned(t, oneAgent())) // no gateway lists the server, and an agent is waiting
	st := c.Step(context.Background(), time.Now())
	if !strings.Contains(st.Problem, "bill") || len(st.Steps) != 0 || process(t, b.pool, "fake-2") == 0 {
		t.Fatalf("the look reports %q and took the steps %+v, want a problem with the bill and no step", st.Problem, st.Steps)
	}
	if err := os.Remove(b.opt.BillFile); err != nil {
		t.Fatal(err)
	}
	if st := c.Step(context.Background(), time.Now()); st.Problem != "" || st.Spent != 0 {
		t.Errorf("with the file removed the look reports %q and $%.2f, want no problem and a bill that starts at nothing", st.Problem, st.Spent)
	}
}
