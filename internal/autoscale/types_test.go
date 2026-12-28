package autoscale_test

import (
	"testing"

	. "github.com/alanyangrice/agentgate/internal/autoscale"
)

var allStates = []State{Stopped, Starting, Ready, Draining}

func TestAStateIsReadBackFromItsOwnName(t *testing.T) {
	for _, s := range allStates {
		got, err := ParseState(s.String())
		if err != nil || got != s {
			t.Errorf("ParseState(%q) = %v, %v; want %v", s.String(), got, err, s)
		}
	}
}

func TestAnUnknownStateIsRefused(t *testing.T) {
	for _, word := range []string{"", "READY", "running", "state(7)", " ready"} {
		if s, err := ParseState(word); err == nil {
			t.Errorf("ParseState(%q) = %v, want an error", word, s)
		}
	}
}

// Every one of the sixteen moves is listed, so a move added to CanBecome by
// mistake fails here.
func TestOnlyTheMovesInAServersLifeAreAllowed(t *testing.T) {
	allowed := map[[2]State]bool{
		{Stopped, Starting}:  true,
		{Starting, Ready}:    true,
		{Starting, Stopped}:  true, // the start failed, or was called off
		{Ready, Draining}:    true,
		{Ready, Stopped}:     true, // the server died
		{Draining, Stopped}:  true,
		{Draining, Ready}:    true, // the load came back
		{Stopped, Ready}:     false,
		{Stopped, Draining}:  false,
		{Stopped, Stopped}:   false,
		{Starting, Starting}: false,
		{Starting, Draining}: false,
		{Ready, Ready}:       false,
		{Ready, Starting}:    false,
		{Draining, Draining}: false,
		{Draining, Starting}: false,
	}
	if len(allowed) != len(allStates)*len(allStates) {
		t.Fatalf("the table has %d moves, want %d", len(allowed), len(allStates)*len(allStates))
	}
	for _, from := range allStates {
		for _, to := range allStates {
			if got := from.CanBecome(to); got != allowed[[2]State{from, to}] {
				t.Errorf("%v to %v: allowed = %v, want %v", from, to, got, !got)
			}
		}
	}
	if State(9).CanBecome(Starting) {
		t.Error("a state that does not exist may not become anything")
	}
}

func TestOnlyAStoppedServerIsFree(t *testing.T) {
	for _, s := range allStates {
		if got, want := s.Billed(), s != Stopped; got != want {
			t.Errorf("%v billed = %v, want %v", s, got, want)
		}
	}
}

func TestEveryStepLeadsToAnAllowedState(t *testing.T) {
	from := map[Step]State{Start: Stopped, Drain: Ready, Resume: Draining, Stop: Draining}
	for step, state := range from {
		if !state.CanBecome(step.To()) {
			t.Errorf("%v takes a %v server to %v, which is not allowed", step, state, step.To())
		}
	}
}

func TestLimitsAreCheckedOnce(t *testing.T) {
	for _, tc := range []struct {
		min, max int
		ok       bool
	}{
		{0, 3, true},
		{1, 1, true},
		{3, 3, true},
		{-1, 3, false}, // negative
		{0, 0, false},  // no server could ever run
		{0, 4, false},  // above the hard limit
		{2, 1, false},  // upside down
	} {
		_, err := NewLimits(tc.min, tc.max)
		if (err == nil) != tc.ok {
			t.Errorf("NewLimits(%d, %d): err = %v, want ok = %v", tc.min, tc.max, err, tc.ok)
		}
	}
}

func TestACountIsAlwaysInsideTheLimits(t *testing.T) {
	limits, err := NewLimits(1, 2)
	if err != nil {
		t.Fatal(err)
	}
	for n, want := range map[int]int{-5: 1, 0: 1, 1: 1, 2: 2, 3: 2, 1000: 2} {
		if got := limits.Count(n).Int(); got != want {
			t.Errorf("Count(%d) = %d, want %d", n, got, want)
		}
	}
	// The only counts made without the limits are no servers at all.
	if got := (Count{}).Int() + None().Int(); got != 0 {
		t.Errorf("None and the zero Count are %d servers, want 0", got)
	}
}

func TestASettingIsReadBackFromItsOwnName(t *testing.T) {
	for _, s := range Settings {
		got, err := ParseSetting(s.String())
		if err != nil || got != s {
			t.Errorf("ParseSetting(%q) = %v, %v; want %v", s.String(), got, err, s)
		}
	}
	if s, err := ParseSetting("medium"); err == nil {
		t.Errorf(`ParseSetting("medium") = %v, want an error`, s)
	}
}

func TestAConfigThatCannotBeRightIsRefused(t *testing.T) {
	if err := testConfig(t, 0, 3).Check(); err != nil {
		t.Fatalf("a good config was refused: %v", err)
	}
	for name, spoil := range map[string]func(*Config){
		"no limits":           func(c *Config) { c.Limits = Limits{} },
		"no slots":            func(c *Config) { c.Shape.Slots = 0 },
		"no memory":           func(c *Config) { c.Shape.Cache = 0 },
		"no quiet period":     func(c *Config) { c.Quiet = 0 },
		"no drain deadline":   func(c *Config) { c.DrainDeadline = 0 },
		"negative cap":        func(c *Config) { c.SpendingCap = -1 },
		"free servers":        func(c *Config) { c.PricePerHour = 0 },
		"servers cannot read": func(c *Config) { c.ReadSpeed = 0 },
	} {
		cfg := testConfig(t, 0, 3)
		spoil(&cfg)
		if cfg.Check() == nil {
			t.Errorf("%s: the config was accepted", name)
		}
	}
}
