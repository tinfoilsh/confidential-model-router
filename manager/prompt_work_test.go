package manager

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/tinfoilsh/confidential-model-router/cacheroute"
	"github.com/tinfoilsh/confidential-model-router/config"
)

// TestCacheRoutePoolCarriesPendingPromptTokens polls a metrics page as an
// engine serves it and reads the figure back from the pool snapshot.
func TestCacheRoutePoolCarriesPendingPromptTokens(t *testing.T) {
	var silenced atomic.Bool
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "# TYPE %[1]s gauge\n%[1]s{model_name=\"m\"} 0\n", waitingMetricName)
		if !silenced.Load() {
			fmt.Fprintf(w, "# TYPE %[1]s gauge\n%[1]s{model_name=\"m\",state=\"running\"} 1200\n%[1]s{model_name=\"m\",state=\"queued\"} 300\n", pendingMetricName)
		}
	}))
	defer ts.Close()
	m := newTestModel("reporting", "silent")
	metrics := newTestMetrics(strings.TrimPrefix(ts.URL, "https://"), m.Overload)
	metrics.client = ts.Client()
	m.Enclaves["reporting"].metrics = metrics
	candidate := func(host string) cacheroute.Candidate {
		t.Helper()
		for _, c := range m.CacheRoutePool().Candidates {
			if c.Host == host {
				return c
			}
		}
		t.Fatalf("%s is not a candidate", host)
		return cacheroute.Candidate{}
	}

	metrics.scrape(t.Context())
	if c := candidate("reporting"); !c.PendingKnown || c.PendingTokens != 1500 {
		t.Fatalf("pending prompt tokens = %d known=%v, want the 1500 of the running and queued requests", c.PendingTokens, c.PendingKnown)
	}
	if c := candidate("silent"); c.PendingKnown {
		t.Fatal("an engine that reports no pending prompt tokens must have no figure")
	}
	exported := BackendPendingPromptTokens.WithLabelValues(metrics.model, metrics.host)
	if got := testutil.ToFloat64(exported); got != 1500 {
		t.Fatalf("the router exports %v pending prompt tokens for the replica, want the engine's 1500", got)
	}
	started := m.Enclaves["reporting"].ChargePrompt(700)
	if c := candidate("reporting"); c.PendingTokens != 2200 {
		t.Fatalf("pending prompt tokens = %d, want the engine's 1500 and the 700 of a request with no token yet", c.PendingTokens)
	}
	metrics.scrape(t.Context())
	if got := testutil.ToFloat64(exported); got != 2200 {
		t.Fatalf("the router exports %v pending prompt tokens at the next poll, want the engine's 1500 and the 700 charged", got)
	}
	started()
	started()
	if c := candidate("reporting"); c.PendingTokens != 1500 {
		t.Fatalf("pending prompt tokens = %d after the request's first token, want the engine's 1500", c.PendingTokens)
	}
	counts, _ := metrics.latestSample()
	metrics.updateLatest(counts, time.Now().Add(-sampleStalenessLimit-time.Second))
	if c := candidate("reporting"); c.PendingKnown {
		t.Fatal("a stale sample must leave no figure")
	}

	series := testutil.CollectAndCount(BackendPendingPromptTokens)
	silenced.Store(true)
	metrics.scrape(t.Context())
	if got := testutil.CollectAndCount(BackendPendingPromptTokens); got != series-1 {
		t.Fatalf("an engine that stops exporting the figure must lose its series: %d series, want %d", got, series-1)
	}
}

// TestPromptChargeEndsAtItsLastPoll charges prompts to a replica whose engine
// reports no pending prompt work at any poll, and releases them late.
func TestPromptChargeEndsAtItsLastPoll(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "# TYPE %[1]s gauge\n%[1]s 0\n# TYPE %[2]s gauge\n%[2]s{state=\"running\"} 0\n%[2]s{state=\"queued\"} 0\n", waitingMetricName, pendingMetricName)
	}))
	defer ts.Close()
	m := newTestModel("replica", "other")
	enclave := m.Enclaves["replica"]
	enclave.metrics = newTestMetrics(strings.TrimPrefix(ts.URL, "https://"), m.Overload)
	enclave.metrics.client = ts.Client()
	poll := func(times int) {
		for range times {
			enclave.metrics.scrape(t.Context())
		}
	}
	check := func(want int, when string) {
		t.Helper()
		if c := enclave.cacheRouteCandidate(); c.PendingTokens != want || !c.PendingKnown {
			t.Fatalf("%s: %d pending prompt tokens (known=%v), want %d", when, c.PendingTokens, c.PendingKnown, want)
		}
	}

	// A charge made just before a poll lasts one interval less than its polls.
	if shortest := (chargePolls - 1) * defaultMetricsPollInterval; shortest < 3*time.Second {
		t.Fatalf("a charge can end after %s, too early for a large body to reach the engine's queue", shortest)
	}
	poll(1)
	// Three requests that are not streamed and generate for a minute.
	var ended []func()
	for range 3 {
		ended = append(ended, enclave.ChargePrompt(150_000))
	}
	check(450_000, "before any poll")
	poll(chargePolls - 1)
	check(450_000, "one poll before the last, while the engine may not have queued them")
	lateFirstToken := enclave.ChargePrompt(1000)
	poll(1)
	check(1000, "after their last poll, with the three requests still generating")
	for _, end := range ended {
		end()
	}
	check(1000, "when the three requests end")
	poll(chargePolls - 1)
	check(0, "after the last poll of a streamed prompt whose first token is late")
	lateFirstToken()
	check(0, "at that late first token")

	early, late := enclave.ChargePrompt(700), enclave.ChargePrompt(300)
	poll(1)
	early()
	check(300, "at a first token after one poll")
	poll(chargePolls - 2)
	late()
	check(0, "at a first token one poll before the last")
	poll(1)
	check(0, "after a poll of prompts already released")
}

// TestBurstInsideOnePollStaysWithinTheInFlightCap selects the first turns of
// one conversation that arrive together: all decided on one snapshot, which
// shows no pending prompt work, and none is released.
func TestBurstInsideOnePollStaysWithinTheInFlightCap(t *testing.T) {
	const burst, delta = 12, 1
	m := newTestModel("a", "b", "c")
	inflightDelta := delta
	m.CacheRoute = &config.CacheRouteConfig{Mode: "enforced", MinPromptBytes: 1, KeyByConversation: true, MaxPendingPromptTokens: 1000, MaxInflightDelta: &inflightDelta}
	for _, enclave := range m.Enclaves {
		enclave.metrics.updateLatest(requestCounts{hasWaiting: true, hasPending: true}, time.Now())
	}
	shadow := cacheroute.NewShadow(prometheus.NewRegistry())
	defer shadow.Close()
	settings := m.CacheRouteSettings()
	body := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "one conversation"}}}
	req := cacheroute.ExtractRequest(body, "/v1/chat/completions", "salt", settings)

	decision := shadow.Decide("test-model", req, m.CacheRoutePool(), settings)
	for range burst {
		if enclave, _, _, _, _ := m.SelectServing(decision.Order, true, nil, nil, m.Overload); enclave == nil {
			t.Fatal("no replica selected")
		}
	}
	least, most := burst, 0
	for _, c := range m.CacheRoutePool().Candidates {
		least, most = min(least, c.InFlight), max(most, c.InFlight)
	}
	if most-least > delta+1 {
		t.Fatalf("a burst of %d left one replica %d requests deeper than another, beyond the in-flight cap of %d", burst, most-least, delta)
	}
}
