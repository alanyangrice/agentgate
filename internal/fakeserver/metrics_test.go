package fakeserver

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/alanyangrice/agentgate/internal/openai"
)

// metric reads one number from the server's /metrics page, as Prometheus
// would. Every line there carries vLLM's two labels.
func metric(t *testing.T, url, name string) float64 {
	t.Helper()
	resp, err := http.Get(url + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	page, _ := io.ReadAll(resp.Body)
	prefix := name + `{engine="0",model_name="fake-model"} `
	for _, line := range strings.Split(string(page), "\n") {
		if rest, ok := strings.CutPrefix(line, prefix); ok {
			v, err := strconv.ParseFloat(rest, 64)
			if err != nil {
				t.Fatalf("%s is %q, not a number", name, rest)
			}
			return v
		}
	}
	t.Fatalf("/metrics has no line that starts %q:\n%s", prefix, page)
	return 0
}

// The token counts on /metrics are the ones the server told its callers in
// each reply's usage. A dashboard adds up the first, and the gateway the
// second, so the two must agree.
func TestMetricsCountTheTokensTheRepliesReported(t *testing.T) {
	ts := httptest.NewServer(New(Config{Behavior: Behavior{ReplyTokens: 5}}).Handler())
	defer ts.Close()
	first := `{"role":"user","content":"` + strings.Repeat("word ", 80) + `"}`
	var prompt, cached, written int
	say := func(messages string) {
		var reply openai.Chunk
		resp := post(t, ts.URL+"/v1/chat/completions", `{"model":"fake-model","messages":[`+messages+`]}`)
		if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil || reply.Usage == nil {
			t.Fatalf("reply has no usage (%v)", err)
		}
		prompt, cached, written = prompt+reply.Usage.PromptTokens, cached+reply.Usage.Cached(), written+reply.Usage.CompletionTokens
	}

	say(first)
	if got := metric(t, ts.URL, "vllm:prompt_tokens_cached_total"); got != 0 {
		t.Errorf("after one cold prompt, %v cached prompt tokens are reported, want 0", got)
	}
	say(first + `,{"role":"assistant","content":"ok"},{"role":"user","content":"and then?"}`)
	if cached < 90 || written != 10 {
		t.Fatalf("the replies reported %d cached and %d written tokens, want the first turn cached and 10 written", cached, written)
	}
	for name, want := range map[string]int{
		"vllm:prompt_tokens_total":        prompt,
		"vllm:prompt_tokens_cached_total": cached,
		"vllm:generation_tokens_total":    written,
	} {
		if got := metric(t, ts.URL, name); got != float64(want) {
			t.Errorf("%s is %v, and the replies' usage adds up to %d", name, got, want)
		}
	}
	if running, waiting := metric(t, ts.URL, "vllm:num_requests_running"), metric(t, ts.URL, "vllm:num_requests_waiting"); running != 0 || waiting != 0 {
		t.Errorf("with every reply finished, %v requests are reported running and %v waiting, want none", running, waiting)
	}
}

// What is running, what waits inside the server and how full its memory is
// are reported as they are at that moment, and a preemption is counted.
func TestMetricsShowWhatIsRunningAndWaitingAndHowFullMemoryIs(t *testing.T) {
	fake := New(Config{CacheTokens: 400, Behavior: Behavior{TokensPerSecond: 20}})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()

	// Two run and one waits, so that the two numbers cannot be taken for
	// each other.
	first, second := ask(ts.URL, 100, 4), ask(ts.URL, 100, 4)
	waitFor(t, "the first two requests are running", func() bool { return fake.Stats().TokensHeld >= 200 })
	large := ask(ts.URL, 250, 4) // 200 + 250 is more than 400, so it waits inside the server
	waitFor(t, "the large request waits", func() bool { return fake.Stats().Waited == 1 })

	if got := metric(t, ts.URL, "vllm:num_requests_running"); got != 2 {
		t.Errorf("%v requests reported running, want 2", got)
	}
	if got := metric(t, ts.URL, "vllm:num_requests_waiting"); got != 1 {
		t.Errorf("%v requests reported waiting, want 1", got)
	}
	// 200 prompt tokens and at most 8 reply tokens of 400.
	if got := metric(t, ts.URL, "vllm:kv_cache_usage_perc"); got < 0.5 || got > 0.52 {
		t.Errorf("memory is reported %v full, want between 0.50 and 0.52: two requests of 100 to 104 tokens each in 400", got)
	}
	wantWhole(t, 4, first, second, large)
	if got := metric(t, ts.URL, "vllm:kv_cache_usage_perc"); got != 0 {
		t.Errorf("memory is reported %v full with nothing running, want 0", got)
	}
	if got := metric(t, ts.URL, "vllm:num_preemptions_total"); got != 0 {
		t.Errorf("%v preemptions reported, want 0: waiting for room is not a preemption", got)
	}
}

func TestMetricsCountAPreemption(t *testing.T) {
	// As in TestRepliesThatOutgrowMemoryPreemptTheNewestRequest.
	fake := New(Config{CacheTokens: 100, Behavior: Behavior{TokensPerSecond: 400}})
	ts := httptest.NewServer(fake.Handler())
	defer ts.Close()
	first := ask(ts.URL, 10, 60)
	waitFor(t, "the first request is running", func() bool { return fake.Stats().TokensHeld >= 10 })
	second := ask(ts.URL, 10, 60)
	wantWhole(t, 60, first, second)
	if got := metric(t, ts.URL, "vllm:num_preemptions_total"); got != 1 {
		t.Errorf("%v preemptions reported, want 1", got)
	}
	// A preempted request reads again what it had. It does not write it
	// again, so each reply token is counted once.
	if got := metric(t, ts.URL, "vllm:generation_tokens_total"); got != 120 {
		t.Errorf("%v reply tokens reported for two replies of 60, want 120", got)
	}
}
