// Package monitoring holds the dashboards and the alert rules in
// deploy/monitoring to what they promise.
//
// Two tests read the files alone and run with every "make test": each
// panel says in plain words what it shows, and each alert has a test case
// in which it fires and one in which it stays quiet.
//
// The other two need Prometheus and Grafana running beside the real
// programs, so they are skipped unless asked for:
//
//	make dashboards-verify
//
// They ask Grafana for every panel as a browser would, over the time the
// programs ran, and fail on a panel that has nothing to draw. A misspelt
// metric name, or a number no program reports, draws an empty panel and
// never an error, so nothing else would notice it.
package monitoring

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

const dir = "../../deploy/monitoring"

// panel is the part of a Grafana panel these tests read.
type panel struct {
	ID          int    `json:"id"`
	Type        string `json:"type"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Datasource  struct {
		UID string `json:"uid"`
	} `json:"datasource"`
	Targets []struct {
		RefID string `json:"refId"`
		Expr  string `json:"expr"`
	} `json:"targets"`
	Panels []panel `json:"panels"` // of a row that is folded shut
}

// dashboards reads every dashboard file and returns its panels by file
// name, rows left out.
func dashboards(t *testing.T) map[string][]panel {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "grafana/dashboards/*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no dashboard files found: %v", err)
	}
	all := map[string][]panel{}
	for _, file := range files {
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var board struct {
			Panels []panel `json:"panels"`
		}
		if err := json.Unmarshal(text, &board); err != nil {
			t.Fatalf("%s is not a dashboard Grafana can read: %v", file, err)
		}
		var flat []panel
		for _, p := range board.Panels {
			flat = append(flat, p.Panels...)
			if p.Type != "row" {
				flat = append(flat, p)
			}
		}
		all[filepath.Base(file)] = flat
	}
	return all
}

func TestEveryPanelSaysWhatItShowsAndAsksPrometheus(t *testing.T) {
	for file, panels := range dashboards(t) {
		seen := map[int]bool{}
		for _, p := range panels {
			name := fmt.Sprintf("%s, panel %q", file, p.Title)
			if p.Title == "" {
				t.Errorf("%s, panel %d has no title", file, p.ID)
			}
			// The description is what a reader new to the system gets
			// when they hover over the title. A few words are not one.
			if len(strings.Fields(p.Description)) < 8 {
				t.Errorf("%s does not say what it shows; its description is %q", name, p.Description)
			}
			if p.Datasource.UID != "prometheus" {
				t.Errorf("%s reads the data source %q; the one that is set up is \"prometheus\"", name, p.Datasource.UID)
			}
			if len(p.Targets) == 0 {
				t.Errorf("%s asks for nothing", name)
			}
			for _, q := range p.Targets {
				if strings.TrimSpace(q.Expr) == "" {
					t.Errorf("%s, query %s is empty", name, q.RefID)
				}
			}
			if seen[p.ID] {
				t.Errorf("%s shares its id %d with another panel, and Grafana would draw only one of them", name, p.ID)
			}
			seen[p.ID] = true
		}
	}
}

// rules is the part of a Prometheus rule file these tests read.
type rules struct {
	Groups []struct {
		Rules []struct {
			Alert string `yaml:"alert"`
			Expr  string `yaml:"expr"`
		} `yaml:"rules"`
	} `yaml:"groups"`
}

func readRules(t *testing.T, name string) rules {
	t.Helper()
	text, err := os.ReadFile(filepath.Join(dir, "rules", name))
	if err != nil {
		t.Fatal(err)
	}
	var r rules
	if err := yaml.Unmarshal(text, &r); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return r
}

func TestEveryAlertHasACaseWhereItFiresAndOneWhereItStaysQuiet(t *testing.T) {
	text, err := os.ReadFile(filepath.Join(dir, "rules/alerts_test.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var cases struct {
		Tests []struct {
			Alerts []struct {
				Name string `yaml:"alertname"`
				Want []any  `yaml:"exp_alerts"`
			} `yaml:"alert_rule_test"`
		} `yaml:"tests"`
	}
	if err := yaml.Unmarshal(text, &cases); err != nil {
		t.Fatal(err)
	}
	fires, quiet := map[string]bool{}, map[string]bool{}
	for _, c := range cases.Tests {
		for _, a := range c.Alerts {
			if len(a.Want) > 0 {
				fires[a.Name] = true
			} else {
				quiet[a.Name] = true
			}
		}
	}
	alerts := 0
	for _, g := range readRules(t, "alerts.yml").Groups {
		for _, r := range g.Rules {
			if r.Alert == "" {
				continue
			}
			alerts++
			if !fires[r.Alert] {
				t.Errorf("no case in alerts_test.yml expects %s to fire", r.Alert)
			}
			if !quiet[r.Alert] {
				t.Errorf("no case in alerts_test.yml expects %s to stay quiet", r.Alert)
			}
		}
	}
	if alerts == 0 {
		t.Error("alerts.yml holds no alert")
	}
}

// name matches one metric name in a query. Every number the dashboards
// and alerts read has one of these beginnings, and no PromQL function or
// label has.
var name = regexp.MustCompile(`\b(?:gateway[_:]|cloud:|vllm:|DCGM_)[A-Za-z0-9_:]*|\bALERTS\b|\bup\b`)

var quoted = regexp.MustCompile(`"[^"]*"`)

// allowedEmpty says why a query may have nothing to show on this run, or
// returns "" when it must show something.
func allowedEmpty(expr string) string {
	switch {
	case strings.Contains(expr, "DCGM_"):
		return "it needs a real GPU"
	case strings.Contains(expr, "gateway_ledger_reachable") && os.Getenv("REDIS_URL") == "":
		return "the gateways run without Redis here; set REDIS_URL to check it"
	}
	return ""
}

// live returns where Grafana and Prometheus are and when the run began,
// and skips the test when it was not asked for.
func live(t *testing.T) (grafana, prometheus string, since time.Time) {
	t.Helper()
	grafana, prometheus = os.Getenv("MONITORING_GRAFANA"), os.Getenv("MONITORING_PROMETHEUS")
	if grafana == "" || prometheus == "" {
		t.Skip("needs Prometheus and Grafana beside the real programs: make dashboards-verify")
	}
	sec, err := strconv.ParseInt(os.Getenv("MONITORING_SINCE"), 10, 64)
	if err != nil {
		t.Fatalf("MONITORING_SINCE must be the second the run began: %v", err)
	}
	return grafana, prometheus, time.Unix(sec, 0)
}

// client does not use the machine's proxy: everything asked is on this
// machine.
var client = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{}}

// drawn asks Grafana for one query over the run, as a browser does for a
// panel, and returns how many of the lines that came back hold a number.
func drawn(t *testing.T, grafana, expr string, since time.Time) (int, error) {
	t.Helper()
	// A panel on the GPU dashboard is drawn once for each server. Here
	// it is asked for all of them at once.
	expr = strings.ReplaceAll(expr, `="$server"`, `=~".+"`)
	body, err := json.Marshal(map[string]any{
		"from": strconv.FormatInt(since.UnixMilli(), 10),
		"to":   strconv.FormatInt(time.Now().UnixMilli(), 10),
		"queries": []map[string]any{{
			"refId": "A", "datasource": map[string]string{"type": "prometheus", "uid": "prometheus"},
			"expr": expr, "range": true, "instant": false, "intervalMs": 5000, "maxDataPoints": 500,
		}},
	})
	if err != nil {
		return 0, err
	}
	res, err := client.Post(grafana+"/api/ds/query", "application/json", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	defer func() { _ = res.Body.Close() }()
	var answer struct {
		Results map[string]struct {
			Error  string `json:"error"`
			Frames []struct {
				Data struct {
					Values [][]any `json:"values"`
				} `json:"data"`
			} `json:"frames"`
		} `json:"results"`
	}
	if err := json.NewDecoder(res.Body).Decode(&answer); err != nil {
		return 0, fmt.Errorf("Grafana answered %s with something that is not JSON: %w", res.Status, err)
	}
	a, ok := answer.Results["A"]
	if !ok || a.Error != "" || res.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("Grafana answered %s: %s", res.Status, a.Error)
	}
	lines := 0
	for _, f := range a.Frames {
		// The first list is the times and the rest are values. A value
		// that is missing or not a number draws nothing.
		holds := false
		for _, column := range f.Data.Values[min(1, len(f.Data.Values)):] {
			for _, v := range column {
				if n, ok := v.(float64); ok && !math.IsNaN(n) && !math.IsInf(n, 0) {
					holds = true
				}
			}
		}
		if holds {
			lines++
		}
	}
	return lines, nil
}

func TestEveryPanelDrawsSomethingOnTheRealPrograms(t *testing.T) {
	grafana, _, since := live(t)
	for file, panels := range dashboards(t) {
		full := 0
		var empty []string
		for _, p := range panels {
			for _, q := range p.Targets {
				lines, err := drawn(t, grafana, q.Expr, since)
				why := allowedEmpty(q.Expr)
				switch {
				case err != nil:
					t.Errorf("%s, panel %q, query %s: %v\n%s", file, p.Title, q.RefID, err, q.Expr)
				case lines == 0 && why == "":
					t.Errorf("%s, panel %q, query %s has nothing to draw over the whole run:\n%s", file, p.Title, q.RefID, q.Expr)
				case lines > 0 && strings.Contains(q.Expr, "DCGM_"):
					t.Errorf("%s, panel %q draws GPU hardware numbers, and no fake server has a GPU:\n%s", file, p.Title, q.Expr)
				case lines == 0:
					empty = append(empty, fmt.Sprintf("%q (%s)", p.Title, why))
				default:
					full++
				}
			}
		}
		t.Logf("ok   %s: %d queries on %d panels each drew at least one line, asked through Grafana", file, full, len(panels))
		if len(empty) > 0 {
			t.Logf("note %s: empty on this run, as they should be: %s", file, strings.Join(empty, ", "))
		}
	}
}

func TestEveryNumberAPanelOrAnAlertReadsExistsOnTheRealPrograms(t *testing.T) {
	_, prometheus, since := live(t)
	var exprs []string
	for _, panels := range dashboards(t) {
		for _, p := range panels {
			for _, q := range p.Targets {
				exprs = append(exprs, q.Expr)
			}
		}
	}
	for _, file := range []string{"alerts.yml", "recording.yml"} {
		for _, g := range readRules(t, file).Groups {
			for _, r := range g.Rules {
				exprs = append(exprs, r.Expr)
			}
		}
	}
	read := map[string]string{} // by metric name: a reason it may be missing, or ""
	for _, expr := range exprs {
		// What is between quotes is a label's value, not a name.
		for _, n := range name.FindAllString(quoted.ReplaceAllString(expr, `""`), -1) {
			read[n] = allowedEmpty(n)
		}
	}

	res, err := client.Get(prometheus + "/api/v1/label/__name__/values?start=" + url.QueryEscape(strconv.FormatInt(since.Unix(), 10)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var known struct {
		Data []string `json:"data"`
	}
	if err := json.NewDecoder(res.Body).Decode(&known); err != nil || len(known.Data) == 0 {
		t.Fatalf("Prometheus named no metric at all (%s): %v", res.Status, err)
	}
	var missing []string
	found := 0
	for n, why := range read {
		switch {
		case slices.Contains(known.Data, n):
			found++
		case why == "":
			missing = append(missing, n)
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		t.Errorf("the dashboards or the alerts read numbers that no program reported during the run: %s", strings.Join(missing, ", "))
	}
	t.Logf("ok   of the %d numbers that the panels and the alerts read, the programs reported %d, and the rest need a real GPU or Redis", len(read), found)
}
