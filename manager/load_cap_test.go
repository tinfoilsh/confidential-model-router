package manager

import (
	"testing"
	"time"

	"github.com/tinfoilsh/confidential-model-router/config"
)

const loadCapTestDelta = 2

func newLoadCapTestModel(delta int) *Model {
	m := newTestModel("home", "other")
	m.CacheRoute = &config.CacheRouteConfig{MaxInflightDelta: &delta}
	return m
}

func loadCapInFlight(t *testing.T, m *Model, host string) int {
	t.Helper()
	for _, c := range m.CacheRoutePool().Candidates {
		if c.Host == host {
			return c.InFlight
		}
	}
	t.Fatalf("%s is not a candidate", host)
	return 0
}

// TestLoadCapCountsRequestsOfOtherRouters gives a replica requests that only
// its engines report, as the requests of another router are, and follows the
// figure the load cap compares through a dispatch, a poll and a release.
func TestLoadCapCountsRequestsOfOtherRouters(t *testing.T) {
	m := newLoadCapTestModel(loadCapTestDelta)
	home, other := m.Enclaves["home"], m.Enclaves["other"]
	const othersOnHome = loadCapTestDelta + 4
	observeCounts(home.metrics, 0, othersOnHome)
	observeCounts(other.metrics, 0, 1)

	if got := loadCapInFlight(t, m, "home"); got != othersOnHome {
		t.Fatalf("home counts %d requests in flight, want the %d its engines run for another router", got, othersOnHome)
	}
	order := []string{"home", "other"}
	selected, _, _, _, _ := m.SelectServing(order, true, nil, nil, m.Overload)
	if selected != other {
		t.Fatalf("selected %v, want the replica within the cap: the preferred one runs %d requests of another router", selected, othersOnHome)
	}
	if got := loadCapInFlight(t, m, "other"); got != 2 {
		t.Fatalf("other counts %d requests in flight, want its engines' 1 and the request dispatched since that sample", got)
	}
	observeCounts(other.metrics, 0, 2)
	if got := loadCapInFlight(t, m, "other"); got != 2 {
		t.Fatalf("other counts %d requests in flight after a poll that holds the dispatched request, want 2", got)
	}
	selected.ReleaseDispatch()
	if got := loadCapInFlight(t, m, "other"); got != 2 {
		t.Fatalf("other counts %d requests in flight after the release, want the 2 of its latest sample", got)
	}
	observeCounts(other.metrics, 0, 0)
	other.inflight.Store(3)
	if got := loadCapInFlight(t, m, "other"); got != 3 {
		t.Fatalf("other counts %d requests in flight, want no fewer than this router's own 3", got)
	}
}

// TestLoadCapCountsDispatchesSinceTheSample sends a burst inside one poll
// interval to a pool that another router has loaded evenly.
func TestLoadCapCountsDispatchesSinceTheSample(t *testing.T) {
	const delta, sampled = 1, 3
	m := newLoadCapTestModel(delta)
	for _, enclave := range m.Enclaves {
		observeCounts(enclave.metrics, 0, sampled)
	}
	var landed []string
	for range delta + 2 {
		selected, _, _, _, _ := m.SelectServing([]string{"home", "other"}, true, nil, nil, m.Overload)
		landed = append(landed, selected.host)
	}
	if landed[0] != "home" || landed[delta] != "home" || landed[delta+1] != "other" {
		t.Fatalf("the burst landed on %v, want the preferred replica until it is %d requests deeper than the other", landed, delta)
	}
}

// TestLoadCapComparesOneKindOfCount leaves one replica without a count from
// its engines: the cap then compares this router's own counts for both.
func TestLoadCapComparesOneKindOfCount(t *testing.T) {
	for name, withoutCount := range map[string]func(*enclaveMetrics){
		"a sample without running requests": func(metrics *enclaveMetrics) { observe(metrics, 0) },
		"a stale sample": func(metrics *enclaveMetrics) {
			counts, _ := metrics.latestSample()
			metrics.updateLatest(counts, time.Now().Add(-sampleStalenessLimit-time.Second))
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newLoadCapTestModel(loadCapTestDelta)
			observeCounts(m.Enclaves["home"].metrics, 0, loadCapTestDelta+4)
			withoutCount(m.Enclaves["other"].metrics)
			m.Enclaves["home"].inflight.Store(1)
			for host, want := range map[string]int{"home": 1, "other": 0} {
				if got := loadCapInFlight(t, m, host); got != want {
					t.Fatalf("%s counts %d requests in flight, want this router's own %d", host, got, want)
				}
			}
		})
	}
	m := newLoadCapTestModel(loadCapTestDelta)
	observeCounts(m.Enclaves["home"].metrics, 0, loadCapTestDelta+4)
	observe(m.Enclaves["other"].metrics, 0)
	if selected, _, _, _, _ := m.SelectServing([]string{"home", "other"}, true, nil, nil, m.Overload); selected.host != "home" {
		t.Fatalf("selected %s, want the preferred replica: its engines' count has no counterpart on the other", selected.host)
	}
}
