package manager

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tinfoilsh/confidential-model-router/cacheroute"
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
	counts, _ := metrics.latestSample()
	metrics.updateLatest(counts, time.Now().Add(-sampleStalenessLimit-time.Second))
	if c := candidate("reporting"); c.PendingKnown {
		t.Fatal("a stale sample must leave no figure")
	}
}
