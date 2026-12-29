package main

import (
	"encoding/xml"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/alanyangrice/agentgate/internal/autoscale"
	"github.com/alanyangrice/agentgate/internal/autoscale/sim"
)

func TestTheChartHasEveryDialedRuleAtEverySettingAndEachRuleWithoutADial(t *testing.T) {
	m := sim.Default()
	picture := chart(m, 0, 1)

	// It is a picture a browser can draw.
	d := xml.NewDecoder(strings.NewReader(picture))
	for {
		if _, err := d.Token(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("the chart is not well-formed: %v", err)
		}
	}
	// Each point says what it is and where it sits, and the place is the
	// one the tables give for that rule at that setting.
	for _, d := range dialed {
		for _, dial := range autoscale.Settings {
			p := measure(m, d.candidate, dial, 0, 1)
			want := fmt.Sprintf("<title>%s, %v: $%.2f, %.1f s</title>", d.name, dial, p.dollars, p.seconds)
			if !strings.Contains(picture, want) {
				t.Errorf("the chart has no point %q", want)
			}
		}
	}
	for _, c := range alone {
		p := measure(m, c.candidate, autoscale.Balanced, 0, 1)
		if want := fmt.Sprintf("%s: $%.0f, %.1f s", c.name, p.dollars, p.seconds); !strings.Contains(picture, want) {
			t.Errorf("the chart does not name %q", want)
		}
	}
	// The dial moves a rule: its cheapest setting costs less than its
	// fastest, and its requests do not take less time.
	for _, d := range dialed {
		cheap, fast := measure(m, d.candidate, autoscale.Cheapest, 0, 1), measure(m, d.candidate, autoscale.Fastest, 0, 1)
		if cheap.dollars >= fast.dollars || cheap.seconds < fast.seconds {
			t.Errorf("%s: cheapest is $%.2f and %.1f s, fastest $%.2f and %.1f s", d.name, cheap.dollars, cheap.seconds, fast.dollars, fast.seconds)
		}
	}
}
