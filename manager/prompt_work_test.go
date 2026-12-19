package manager

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tinfoilsh/confidential-model-router/cacheroute"
	"github.com/tinfoilsh/confidential-model-router/config"
)

// TestCacheRoutePoolCarriesPendingPromptTokens polls a metrics page as an
// engine serves it and reads the figure back from the pool snapshot.
func TestCacheRoutePoolCarriesPendingPromptTokens(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "# TYPE %[1]s gauge\n%[1]s{model_name=\"m\"} 0\n# TYPE %[2]s gauge\n%[2]s{model_name=\"m\",state=\"running\"} 1200\n%[2]s{model_name=\"m\",state=\"queued\"} 300\n", waitingMetricName, pendingMetricName)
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
	started := m.Enclaves["reporting"].ChargePrompt(700)
	if c := candidate("reporting"); c.PendingTokens != 2200 {
		t.Fatalf("pending prompt tokens = %d, want the engine's 1500 and the 700 of a request with no token yet", c.PendingTokens)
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
}

func TestPromptWorkCapReplacesTheInFlightCapAtSelection(t *testing.T) {
	m := newTieredTestModel()
	primary, spill, policy := m.ReservationPools(Caller{OrgID: reservationOverloadOrg})
	cap := 0
	m.CacheRoute = &config.CacheRouteConfig{MaxInflightDelta: &cap, KeyByConversation: true, MaxPendingPromptTokens: 1000}
	m.Enclaves["warm"].inflight.Store(1)
	selected := func() string {
		t.Helper()
		enclave, _, _, _, _ := m.SelectServing([]string{"warm", "sibling"}, true, primary, spill, policy)
		defer enclave.ReleaseDispatch()
		return enclave.host
	}

	if got := selected(); got != "sibling" {
		t.Fatalf("a replica without a figure must keep the in-flight cap: selected %s", got)
	}
	m.Enclaves["warm"].metrics.updateLatest(requestCounts{hasWaiting: true, hasRunning: true, hasPending: true}, time.Now())
	if got := selected(); got != "warm" {
		t.Fatalf("the in-flight count must not move a request from a replica judged by its pending prompt tokens: selected %s", got)
	}
	m.CacheRoute.MaxPendingPromptTokens = 0
	if got := selected(); got != "sibling" {
		t.Fatalf("a model without the prompt-work cap must keep the in-flight cap: selected %s", got)
	}
}
