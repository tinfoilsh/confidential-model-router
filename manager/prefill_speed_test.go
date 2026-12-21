package manager

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// prefillPage writes a metrics page of two engines that have computed the
// given prompt tokens in the given seconds of prefill between them.
func prefillPage(w http.ResponseWriter, tokens, seconds float64) {
	fmt.Fprintf(w, "# TYPE %[1]s gauge\n%[1]s{model_name=\"m\"} 0\n", waitingMetricName)
	for name, sum := range map[string]float64{prefillTokensMetricName: tokens, prefillSecondsMetricName: seconds} {
		fmt.Fprintf(w, "# TYPE %s histogram\n", name)
		for _, engine := range []string{"0", "1"} {
			fmt.Fprintf(w, "%[1]s_bucket{engine=%[2]q,le=\"+Inf\"} 40\n%[1]s_sum{engine=%[2]q} %[3]v\n%[1]s_count{engine=%[2]q} 40\n", name, engine, sum/2)
		}
	}
}

// TestCacheRoutePoolCarriesPrefillSpeed polls a metrics page as engines
// serve it and reads their prefill speed back from the pool snapshot.
func TestCacheRoutePoolCarriesPrefillSpeed(t *testing.T) {
	const (
		tokens  = 8 * minSpeedPrefillTokens
		seconds = 640.0
	)
	var served atomic.Int64
	served.Store(tokens)
	var silenced atomic.Bool
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if silenced.Load() {
			fmt.Fprintf(w, "# TYPE %[1]s gauge\n%[1]s{model_name=\"m\"} 0\n", waitingMetricName)
			return
		}
		prefillPage(w, float64(served.Load()), seconds)
	}))
	defer ts.Close()
	m := newTestModel("reporting", "silent")
	metrics := newTestMetrics(strings.TrimPrefix(ts.URL, "https://"), m.Overload)
	metrics.client = ts.Client()
	m.Enclaves["reporting"].metrics = metrics
	speed := func(host string) float64 {
		t.Helper()
		for _, c := range m.CacheRoutePool().Candidates {
			if c.Host == host {
				return c.Speed
			}
		}
		t.Fatalf("%s is not a candidate", host)
		return 0
	}

	metrics.scrape(t.Context())
	if got, want := speed("reporting"), tokens/seconds; got != want {
		t.Fatalf("prefill speed = %v, want the %v tokens a second of both engines together", got, want)
	}
	if got := speed("silent"); got != 0 {
		t.Fatalf("an engine that reports no prefill sums has speed %v, want none", got)
	}
	exported := BackendPrefillSpeed.WithLabelValues(metrics.model, metrics.host)
	if got, want := testutil.ToFloat64(exported), tokens/seconds; got != want {
		t.Fatalf("the router exports a prefill speed of %v, want %v", got, want)
	}

	series := testutil.CollectAndCount(BackendPrefillSpeed)
	served.Store(minSpeedPrefillTokens - 1)
	metrics.scrape(t.Context())
	if got := speed("reporting"); got != 0 {
		t.Fatalf("engines that have computed too little have speed %v, want none", got)
	}
	if got := testutil.CollectAndCount(BackendPrefillSpeed); got != series-1 {
		t.Fatalf("engines that have computed too little must have no series: %d series, want %d", got, series-1)
	}

	served.Store(tokens)
	metrics.scrape(t.Context())
	silenced.Store(true)
	metrics.scrape(t.Context())
	if got := speed("reporting"); got != 0 {
		t.Fatalf("engines that stop exporting the sums have speed %v, want none", got)
	}
}

func TestPrefillSumsMustBeValidHistograms(t *testing.T) {
	page := func(tokensType, tokensSum string) string {
		return fmt.Sprintf("# TYPE %[1]s gauge\n%[1]s 0\n", waitingMetricName) +
			fmt.Sprintf("# TYPE %[1]s %[2]s\n%[1]s_sum %[3]s\n%[1]s_count 4\n", prefillTokensMetricName, tokensType, tokensSum) +
			fmt.Sprintf("# TYPE %[1]s histogram\n%[1]s_sum 300\n%[1]s_count 4\n", prefillSecondsMetricName)
	}
	valid, err := extractRequestCounts(strings.NewReader(page("histogram", "6e6")))
	if err != nil || valid.prefillSpeed() != 6e6/300 {
		t.Fatalf("speed = %v (err %v), want the sums' ratio", valid.prefillSpeed(), err)
	}
	for name, body := range map[string]string{
		"a sum that is not a number": page("histogram", "NaN"),
		"a summary by the same name": page("summary", "6e6"),
	} {
		counts, err := extractRequestCounts(strings.NewReader(body))
		if err != nil {
			t.Fatalf("%s must not fail the sample: %v", name, err)
		}
		if counts.hasPrefill || counts.prefillSpeed() != 0 || !counts.hasWaiting {
			t.Fatalf("%s must leave the speed unknown and the queue depth read: %+v", name, counts)
		}
	}
}
