package manager

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/tinfoilsh/confidential-model-router/config"
)

// newTestMetrics installs the real policy state without starting a poller.
func newTestMetrics(host string, policy *config.OverloadConfig) *enclaveMetrics {
	m := newEnclaveMetrics(host, "test-model")
	m.configurePolicies(policy, nil)
	return m
}

func observe(m *enclaveMetrics, waiting float64) {
	m.updateLatest(requestCounts{waiting: waiting, hasWaiting: true}, time.Now())
}

func TestQueueRecoveryAndTelemetry(t *testing.T) {
	const queueLimit = 16
	for _, clear := range []int{0, 12} {
		policy := &config.OverloadConfig{MaxRequestsWaiting: queueLimit, ClearRequestsWaiting: clear}
		m := newTestMetrics(fmt.Sprintf("recovery-%d.example", clear), policy)
		trips := OverloadEventsTotal.WithLabelValues(m.model, m.host)
		recoveries := RecoveryEventsTotal.WithLabelValues(m.model, m.host)
		tripBase, recoveryBase := testutil.ToFloat64(trips), testutil.ToFloat64(recoveries)
		_, resolvedClear := policy.Marks()
		for _, step := range []struct {
			waiting int
			want    routingTier
		}{
			{queueLimit - 1, tierBusy},
			{queueLimit, tierOverloaded},
			{queueLimit - 1, tierOverloaded},
			{resolvedClear + 1, tierOverloaded},
			{resolvedClear, tierBusy},
			{0, tierPreferred},
		} {
			observe(m, float64(step.waiting))
			if tier, _ := m.tier(policy, 0); tier != step.want {
				t.Fatalf("clear=%d waiting=%d tier=%v, want %v", clear, step.waiting, tier, step.want)
			}
			wantGauge := float64(0)
			if step.want == tierOverloaded {
				wantGauge = 1
			}
			if got := testutil.ToFloat64(BackendOverloaded.WithLabelValues(m.model, m.host)); got != wantGauge {
				t.Fatalf("telemetry=%v, want %v from the same recovery state", got, wantGauge)
			}
		}
		if testutil.ToFloat64(trips)-tripBase != 1 || testutil.ToFloat64(recoveries)-recoveryBase != 1 {
			t.Fatal("queue oscillation counted more than one overload/recovery episode")
		}
	}
}

func TestPolicyReloadReevaluatesSample(t *testing.T) {
	const initialLimit = 8
	server := httptest.NewTLSServer(http.HandlerFunc(http.NotFound))
	defer server.Close()
	m := newTestMetrics(strings.TrimPrefix(server.URL, "https://"), &config.OverloadConfig{MaxRequestsWaiting: initialLimit})
	m.client = server.Client()
	defer m.shutdown()
	observe(m, initialLimit+1)
	BackendQueueDepth.WithLabelValues(m.model, m.host).Set(initialLimit + 1)
	BackendRunningRequests.WithLabelValues(m.model, m.host).Set(runningRequestLimit)
	for _, step := range []struct {
		policy *config.OverloadConfig
		want   routingTier
	}{
		{&config.OverloadConfig{MaxRequestsWaiting: 2 * initialLimit}, tierBusy},
		{&config.OverloadConfig{MaxRequestsWaiting: initialLimit}, tierOverloaded},
		{&config.OverloadConfig{}, tierPreferred},
		{&config.OverloadConfig{MaxRequestsWaiting: initialLimit}, tierUnknown},
		{nil, tierPreferred},
	} {
		m.setPolicies(step.policy, nil)
		if tier, _ := m.tier(step.policy, 0); tier != step.want || pollingActive(m) != step.policy.Enabled() {
			t.Fatalf("policy=%+v tier=%v polling=%v, want tier=%v", step.policy, tier, pollingActive(m), step.want)
		}
		if !step.policy.Enabled() && (len(m.queueOverloads) != 0 || testutil.ToFloat64(BackendOverloaded.WithLabelValues(m.model, m.host)) != 0) {
			t.Fatal("disabling the policy retained overload state")
		}
		if !step.policy.Enabled() {
			if BackendQueueDepth.DeleteLabelValues(m.model, m.host) {
				t.Fatal("disabling polling retained a queue depth series")
			}
			if BackendRunningRequests.DeleteLabelValues(m.model, m.host) {
				t.Fatal("disabling polling retained a running requests series")
			}
		}
	}
}

func TestScrapeQueueRecovery(t *testing.T) {
	const queueLimit = 16
	var depth atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, "%s{model_name=\"gpt-oss-120b\"} %d\n", waitingMetricName, depth.Load())
	}))
	defer server.Close()
	policy := &config.OverloadConfig{MaxRequestsWaiting: queueLimit}
	m := newTestMetrics(strings.TrimPrefix(server.URL, "https://"), policy)
	m.client = server.Client()
	for _, step := range []struct {
		waiting int64
		want    routingTier
	}{
		{queueLimit - 1, tierBusy}, {queueLimit, tierOverloaded},
		{queueLimit - 1, tierOverloaded}, {queueLimit / 2, tierBusy}, {0, tierPreferred},
	} {
		depth.Store(step.waiting)
		m.scrape(t.Context())
		if tier, waiting := m.tier(policy, 0); tier != step.want || waiting != float64(step.waiting) {
			t.Fatalf("tier=%v waiting=%v, want %v %d", tier, waiting, step.want, step.waiting)
		}
	}
}

// The poll's own round trip is the speed measurement: without cache affinity
// a replica that answers it later serves fewer requests.
func TestPollRoundTripSteersSelection(t *testing.T) {
	const (
		draws = 2000
		delay = 10 * fasterReplicaMargin
		// The slow replica serves the quarter of requests that draw it twice.
		minQuickShare = 0.65
	)
	serve := func(delay time.Duration) (*httptest.Server, string) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(delay)
			fmt.Fprintf(w, "%s 0\n", waitingMetricName)
		}))
		t.Cleanup(server.Close)
		return server, strings.TrimPrefix(server.URL, "https://")
	}
	quick, quickHost := serve(0)
	slow, slowHost := serve(delay)
	model := newTestModel(quickHost, slowHost)
	for host, server := range map[string]*httptest.Server{quickHost: quick, slowHost: slow} {
		metrics := model.Enclaves[host].metrics
		metrics.client = server.Client()
		metrics.scrape(t.Context())
	}
	slowMetrics := model.Enclaves[slowHost].metrics
	if roundTrip, ok := slowMetrics.smoothedRoundTrip(); !ok || roundTrip < delay {
		t.Fatalf("round trip=%v measured=%v, want at least the poll's %v", roundTrip, ok, delay)
	}
	served := 0
	for range draws {
		selected, _, _, _, _ := model.SelectServing(nil, true, nil, nil, model.Overload)
		selected.ReleaseDispatch()
		if selected.host == quickHost {
			served++
		}
	}
	if share := float64(served) / draws; share < minQuickShare {
		t.Fatalf("the quicker replica served %.3f of requests, want at least %.2f", share, minQuickShare)
	}

	counts, _ := slowMetrics.latestSample()
	slowMetrics.updateLatest(counts, time.Now().Add(-sampleStalenessLimit-time.Second))
	if _, ok := slowMetrics.smoothedRoundTrip(); ok {
		t.Fatal("a stale poll still counts as a measurement")
	}
	slowMetrics.configurePolicies(nil, nil)
	observe(slowMetrics, 0)
	if _, ok := slowMetrics.smoothedRoundTrip(); ok {
		t.Fatal("a measurement outlived its polling")
	}
}
