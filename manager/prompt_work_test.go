package manager

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/tinfoilsh/tinfoil-go"
	"gopkg.in/yaml.v2"

	"github.com/tinfoilsh/confidential-model-router/cacheroute"
	"github.com/tinfoilsh/confidential-model-router/config"
)

const workTestModel = "test-model"

var workTestSettings = cacheroute.SettingsFrom(&config.CacheRouteConfig{Mode: "enforced", MinPromptBytes: 1, PlaceByPromptWork: true})

func newWorkManager() *EnclaveManager {
	return &EnclaveManager{promptTurns: newPromptTurns(promptTurnsKept)}
}

// reports gives e a fresh sample of its metrics page: an engine with pending
// prompt tokens to compute that holds requests.
func reports(e *Enclave, pending, holds float64) {
	counts := requestCounts{running: holds, hasRunning: true, hasWaiting: true, pending: pending, hasPending: true}
	e.metrics.prompts.record(counts, e.metrics.prompts.sent(), time.Now())
}

func pendingOn(t *testing.T, e *Enclave) float64 {
	t.Helper()
	pending, _, unusable := e.metrics.prompts.pending(time.Now())
	if unusable != "" {
		t.Fatalf("%s has no figure: %s", e.host, unusable)
	}
	return pending
}

func unkeyed(tokens int) *cacheroute.Request {
	return &cacheroute.Request{Outcome: cacheroute.OutcomeNoSalt, PromptTokens: tokens}
}

// placed selects a replica of m for work, in the cache-route order given,
// and returns its host. The request ends at once.
func placed(t *testing.T, m *Model, work *PromptWork, order ...string) string {
	t.Helper()
	enclave, _, _, _, _ := m.SelectServingByWork(work, order, true, nil, nil, m.Overload)
	if enclave == nil {
		t.Fatal("no replica selected")
	}
	enclave.ReleaseDispatch()
	return enclave.host
}

func placements(size, outcome string) float64 {
	return testutil.ToFloat64(PromptWorkPlacementsTotal.WithLabelValues(workTestModel, size, outcome))
}

func TestARequestLeavesItsReplicaOnlyForMuchLessPromptWork(t *testing.T) {
	em, m := newWorkManager(), newTestModel("a", "b")
	for _, tc := range []struct {
		pending       float64
		want, outcome string
	}{
		{8192, "a", "kept"},
		{8193, "b", "moved"},
	} {
		reports(m.Enclaves["a"], tc.pending, 0)
		reports(m.Enclaves["b"], 0, 0)
		before := placements("light", tc.outcome)
		work := em.PromptWork(workTestModel, unkeyed(1000), nil, workTestSettings)
		if got := placed(t, m, work, "a", "b"); got != tc.want {
			t.Errorf("%v tokens pending on a: placed on %s, want %s", tc.pending, got, tc.want)
		}
		work.Forwarded()
		if got := placements("light", tc.outcome) - before; got != 1 {
			t.Errorf("%v tokens pending on a: counted %v times as %s", tc.pending, got, tc.outcome)
		}
	}
}

func TestOfReplicasWithTheLeastWorkTheCacheRoutesNextTakesTheRequest(t *testing.T) {
	em, m := newWorkManager(), newTestModel("a", "b", "c")
	a, b, c := m.Enclaves["a"], m.Enclaves["b"], m.Enclaves["c"]
	reports(a, 50_000, 0)
	reports(b, 0, 0)
	reports(c, 0, 0)
	picked := func(order []string, candidates ...*Enclave) map[string]int {
		hosts := map[string]int{}
		for range 64 {
			work := em.PromptWork(workTestModel, unkeyed(1000), nil, workTestSettings)
			hosts[work.place(a, candidates, order, -1, time.Now()).host]++
		}
		return hosts
	}
	for _, candidates := range [][]*Enclave{{a, b, c}, {a, c, b}, {c, b, a}} {
		if hosts := picked([]string{"a", "c", "b"}, candidates...); hosts["c"] != 64 {
			t.Errorf("with c before b in the cache route's order, placed %v", hosts)
		}
	}
	// Replicas that the order does not name each take their part.
	if hosts := picked([]string{"a"}, a, b, c); hosts["b"] == 0 || hosts["c"] == 0 || hosts["a"] != 0 {
		t.Errorf("without an order between b and c, placed %v", hosts)
	}
}

func TestTheLoadCapBoundsWhereARequestMovesForPromptWork(t *testing.T) {
	em, m := newWorkManager(), newTestModel("a", "b", "c")
	a, b, c := m.Enclaves["a"], m.Enclaves["b"], m.Enclaves["c"]
	loadCap := 2
	capped := &config.CacheRouteConfig{Mode: "enforced", MaxInflightDelta: &loadCap, PlaceByPromptWork: true}
	for _, tc := range []struct {
		name     string
		route    *config.CacheRouteConfig
		inflight int64
		want     string
	}{
		{"a replica over the cap", capped, 3, "c"},
		{"a replica at the cap", capped, 2, "b"},
		{"no cap", &config.CacheRouteConfig{Mode: "enforced", PlaceByPromptWork: true}, 3, "b"},
	} {
		m.CacheRoute = tc.route
		reports(a, 50_000, 0)
		reports(b, 0, 0)
		reports(c, 20_000, 0)
		b.inflight.Store(tc.inflight)
		work := em.PromptWork(workTestModel, unkeyed(1000), nil, workTestSettings)
		enclave, _, _, _, _ := m.SelectServingByWork(work, []string{"a", "b", "c"}, true, nil, nil, m.Overload)
		if enclave.host != tc.want {
			t.Errorf("%s: b holds %d requests and the least prompt work: placed on %s, want %s", tc.name, tc.inflight, enclave.host, tc.want)
		}
		enclave.ReleaseDispatch()
	}

	// The replica that selection chose keeps the request, over the cap or
	// not, while none that the cap accepts is better.
	b.inflight.Store(3)
	reports(a, 50_000, 0)
	reports(b, 0, 0)
	reports(c, 20_000, 0)
	work := em.PromptWork(workTestModel, unkeyed(1000), nil, workTestSettings)
	if got := work.place(b, []*Enclave{a, b, c}, nil, loadCap, time.Now()); got != b {
		t.Errorf("a request left the replica chosen for it, which had the least prompt work, for %s", got.host)
	}
}

func TestAHeavyRequestCountsTheRequestsThatAReplicaHolds(t *testing.T) {
	em, m := newWorkManager(), newTestModel("a", "b")
	a, b := m.Enclaves["a"], m.Enclaves["b"]
	for _, tc := range []struct {
		name          string
		tokens        int
		sampled       float64
		inflight      int64
		want, outcome string
	}{
		{"under the heavy threshold", 99_999, 3, 0, "a", "kept"},
		{"at the heavy threshold, an engine that holds requests", 100_000, 3, 0, "b", "moved"},
		{"at the heavy threshold, requests that the router sent since the sample", 100_000, 0, 3, "b", "moved"},
		{"at the heavy threshold, one request held", 100_000, 1, 0, "a", "kept"},
	} {
		reports(a, 0, tc.sampled)
		reports(b, 100_000, 0)
		a.inflight.Store(tc.inflight)
		size := "heavy"
		if tc.tokens < 100_000 {
			size = "light"
		}
		before := placements(size, tc.outcome)
		work := em.PromptWork(workTestModel, unkeyed(tc.tokens), nil, workTestSettings)
		enclave, _, _, _, _ := m.SelectServingByWork(work, []string{"a", "b"}, true, nil, nil, m.Overload)
		if enclave.host != tc.want {
			t.Errorf("%s: placed on %s, want %s", tc.name, enclave.host, tc.want)
		}
		enclave.ReleaseDispatch()
		work.Forwarded()
		if got := placements(size, tc.outcome) - before; got != 1 {
			t.Errorf("%s: counted %v times as %s and %s", tc.name, got, size, tc.outcome)
		}
	}
}

func TestARequestThatContinuesAnotherHasOnlyItsGrowthToComputeThere(t *testing.T) {
	em, m := newWorkManager(), newTestModel("a", "b")
	a, b := m.Enclaves["a"], m.Enclaves["b"]
	system := map[string]any{"role": "system", "content": strings.Repeat("s", 4000)}
	question := map[string]any{"role": "user", "content": strings.Repeat("q", 4000)}
	first := map[string]any{"messages": []any{system, question}}
	second := map[string]any{"messages": []any{
		system, question,
		map[string]any{"role": "assistant", "content": strings.Repeat("a", 400)},
		map[string]any{"role": "user", "content": strings.Repeat("r", 800)},
	}}
	extract := func(body map[string]any) *cacheroute.Request {
		return cacheroute.ExtractRequest(body, "/v1/chat/completions", "salt", workTestSettings)
	}

	reports(a, 0, 0)
	reports(b, 0, 0)
	opening := em.PromptWork(workTestModel, extract(first), nil, workTestSettings)
	// 8032 bytes of text at four bytes a token.
	if opening.own("a") != 2008 || opening.own("b") != 2008 {
		t.Fatalf("a first request has %v on a and %v on b to compute, want 2008 on both", opening.own("a"), opening.own("b"))
	}
	if got := placed(t, m, opening, "a", "b"); got != "a" {
		t.Fatalf("first request placed on %s", got)
	}

	// Before the first request is sent it is no request to continue.
	if unsent := em.PromptWork(workTestModel, extract(second), nil, workTestSettings); unsent.own("a") != 2316 {
		t.Fatalf("a request that was not sent is continued: %v tokens to compute on a", unsent.own("a"))
	}
	opening.Forwarded()

	// The second request has 9267 bytes of text, 2316 tokens: 308 more than
	// the first, which a holds.
	next := em.PromptWork(workTestModel, extract(second), nil, workTestSettings)
	if next.own("a") != 308 || next.own("b") != 2316 {
		t.Fatalf("the second request has %v on a and %v on b to compute, want 308 and 2316", next.own("a"), next.own("b"))
	}
	// With 10,000 tokens pending on a it stays: b would have it compute
	// 2008 more, which leaves b 7,992 lower, within the margin.
	reports(a, 10_000, 0)
	reports(b, 0, 0)
	if got := placed(t, m, next, "a", "b"); got != "a" {
		t.Errorf("a request that continues one on a was placed on %s", got)
	}
	// A request of the same size that continues nothing leaves a.
	reports(a, 10_000, 0)
	reports(b, 0, 0)
	if got := placed(t, m, em.PromptWork(workTestModel, unkeyed(2316), nil, workTestSettings), "a", "b"); got != "b" {
		t.Errorf("a new request of the same size was placed on %s", got)
	}

	// Another caller's request with the same prompt continues nothing.
	other := cacheroute.ExtractRequest(second, "/v1/chat/completions", "another salt", workTestSettings)
	if stranger := em.PromptWork(workTestModel, other, nil, workTestSettings); stranger.own("a") != 2316 {
		t.Errorf("another caller's request has %v tokens to compute on a, want 2316", stranger.own("a"))
	}
}

func TestALaterTurnThatTheRouterMissedIsTakenToBeOnItsKeysFirstReplica(t *testing.T) {
	shadow := cacheroute.NewShadow(prometheus.NewRegistry())
	t.Cleanup(shadow.Close)
	pool := cacheroute.Pool{Size: 2, Candidates: []cacheroute.Candidate{{Host: "a"}, {Host: "b"}}}
	body := func(messages ...any) map[string]any { return map[string]any{"messages": messages} }
	question := map[string]any{"role": "user", "content": strings.Repeat("q", 4000)}
	answer := map[string]any{"role": "assistant", "content": "an answer"}

	later := cacheroute.ExtractRequest(body(question, answer, question), "/v1/chat/completions", "salt", workTestSettings)
	decision := shadow.Decide(workTestModel, later, pool, workTestSettings)
	home, other := decision.Home(), "a"
	if home == "a" {
		other = "b"
	}
	// 8059 bytes of text.
	work := newWorkManager().PromptWork(workTestModel, later, decision, workTestSettings)
	if work.own(home) != 16 || work.own(other) != 2014 {
		t.Errorf("a later turn has %v on its key's first replica and %v on the other to compute, want 16 and 2014", work.own(home), work.own(other))
	}

	opening := cacheroute.ExtractRequest(body(question), "/v1/chat/completions", "salt", workTestSettings)
	work = newWorkManager().PromptWork(workTestModel, opening, shadow.Decide(workTestModel, opening, pool, workTestSettings), workTestSettings)
	// 4015 bytes of text.
	if work.own("a") != 1003 || work.own("b") != 1003 {
		t.Errorf("a first request has %v on a and %v on b to compute, want its whole prompt on both", work.own("a"), work.own("b"))
	}
}

func TestARequestIsPlacedAsWithoutTheRuleWhileAReplicaHasNoFreshReport(t *testing.T) {
	em := newWorkManager()
	for _, tc := range []struct {
		name          string
		sample        func(b *Enclave)
		want, outcome string
	}{
		{"an engine that reports its prompt work", func(b *Enclave) { reports(b, 0, 0) }, "b", "moved"},
		{"an engine that reports none", func(b *Enclave) {
			b.metrics.prompts.record(requestCounts{hasWaiting: true, hasRunning: true}, 0, time.Now())
		}, "a", "unreported"},
		{"a replica that was not sampled", func(b *Enclave) {}, "a", "stale"},
		{"a sample of two seconds ago", func(b *Enclave) {
			b.metrics.prompts.record(requestCounts{hasPending: true}, 0, time.Now().Add(-2*time.Second))
		}, "b", "moved"},
		{"a sample of four seconds ago", func(b *Enclave) {
			b.metrics.prompts.record(requestCounts{hasPending: true}, 0, time.Now().Add(-4*time.Second))
		}, "a", "stale"},
	} {
		m := newTestModel("a", "b")
		reports(m.Enclaves["a"], 50_000, 0)
		tc.sample(m.Enclaves["b"])
		before := placements("light", tc.outcome)
		work := em.PromptWork(workTestModel, unkeyed(1000), nil, workTestSettings)
		if got := placed(t, m, work, "a", "b"); got != tc.want {
			t.Errorf("%s: placed on %s, want %s", tc.name, got, tc.want)
		}
		work.Forwarded()
		if got := placements("light", tc.outcome) - before; got != 1 {
			t.Errorf("%s: counted %v times as %s", tc.name, got, tc.outcome)
		}
	}
}

func TestForwardedPromptsCountAsWorkUntilASampleThatWasAskedForAfterThem(t *testing.T) {
	em, m := newWorkManager(), newTestModel("a", "b")
	a, b := m.Enclaves["a"], m.Enclaves["b"]
	reports(a, 20_000, 0)
	reports(b, 0, 0)
	request := func() string {
		work := em.PromptWork(workTestModel, unkeyed(15_000), nil, workTestSettings)
		return placed(t, m, work, "a", "b")
	}
	// The first leaves a for b, 20,000 lower. With it b is only 5,000
	// lower, and the second stays.
	if first, second := request(), request(); first != "b" || second != "a" {
		t.Fatalf("two requests placed on %s and %s, want b and a", first, second)
	}
	if pendingOn(t, a) != 35_000 || pendingOn(t, b) != 15_000 {
		t.Fatalf("pending: %v on a, %v on b, want 35000 and 15000", pendingOn(t, a), pendingOn(t, b))
	}

	// A page that was asked for after the request holds it.
	reports(b, 9_000, 0)
	if got := pendingOn(t, b); got != 9_000 {
		t.Errorf("after a sample: %v pending on b, want 9000", got)
	}

	// A request forwarded while the replica answers may be missing in its
	// page: it counts beside what the page tells.
	asked := b.metrics.prompts.sent()
	reports(a, 100_000, 0)
	if third := request(); third != "b" {
		t.Fatalf("third request placed on %s", third)
	}
	b.metrics.prompts.record(requestCounts{pending: 4_000, hasPending: true}, asked, time.Now())
	if got := pendingOn(t, b); got != 19_000 {
		t.Errorf("after a sample asked for before the request: %v pending on b, want 19000", got)
	}
}

func TestARetriedRequestCountsOnTheReplicaThatServesIt(t *testing.T) {
	em, m := newWorkManager(), newTestModel("a", "b")
	a, b := m.Enclaves["a"], m.Enclaves["b"]
	reports(a, 0, 0)
	reports(b, 0, 0)
	request := func(turns ...uint64) *PromptWork {
		req := &cacheroute.Request{Outcome: cacheroute.OutcomeKeyed, Key: cacheroute.Key{1}, PromptTokens: 5000, Turns: turns}
		return em.PromptWork(workTestModel, req, nil, workTestSettings)
	}
	work := request(7)
	if got := placed(t, m, work, "a", "b"); got != "a" {
		t.Fatalf("placed on %s", got)
	}
	work.Forwarded()
	work.Retried(b)
	if got := pendingOn(t, b); got != 5000 {
		t.Errorf("%v tokens pending on the replica that serves the retry, want 5000", got)
	}
	if next := request(7, 8); next.own("b") != 16 || next.own("a") != 5000 {
		t.Errorf("the next turn has %v on b and %v on a to compute, want 16 and 5000", next.own("b"), next.own("a"))
	}
}

func TestTheRouterRemembersTheLatestPromptsAndNoMore(t *testing.T) {
	em := &EnclaveManager{promptTurns: newPromptTurns(2)}
	request := func(key byte, turns ...uint64) *PromptWork {
		req := &cacheroute.Request{Outcome: cacheroute.OutcomeKeyed, Key: cacheroute.Key{key}, PromptTokens: 5000, Turns: turns}
		return em.PromptWork(workTestModel, req, nil, workTestSettings)
	}
	forward := func(work *PromptWork) {
		work.enclave = newTestEnclave("a")
		work.Forwarded()
	}
	continues := func(work *PromptWork) bool { return work.own("a") == 16 }

	forward(request(1, 1))
	forward(request(1, 2))
	forward(request(1, 3))
	if continues(request(1, 1, 9)) {
		t.Error("a third prompt did not push the first out")
	}
	if !continues(request(1, 2, 9)) || !continues(request(1, 3, 9)) {
		t.Fatal("the two latest prompts are not remembered")
	}
	if continues(request(2, 3, 9)) {
		t.Error("a prompt is remembered for another routing key")
	}

	// A request takes the place of the one that it continues: the other
	// prompt stays.
	forward(request(1, 3, 4))
	if !continues(request(1, 2, 9)) || !continues(request(1, 3, 4, 9)) {
		t.Error("a request that continues another pushed a third out")
	}
	if got := len(em.promptTurns.entries); got != 2 {
		t.Errorf("%d prompts remembered, want 2", got)
	}
}

const promptWorkPage = `# TYPE vllm:num_requests_running gauge
vllm:num_requests_running{model_name="m"} 2
# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{model_name="m"} 1
`

func TestAPollReadsTheEnginesPromptWork(t *testing.T) {
	var page, served atomic.Value
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served.Store(time.Now())
		fmt.Fprint(w, page.Load())
	}))
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "https://")
	m := newTestMetrics(host, &config.OverloadConfig{MaxRequestsWaiting: testQueueLimit})
	m.client = server.Client()
	m.watchPromptWork(true)
	tokens := BackendPendingPromptTokens.WithLabelValues(workTestModel, host)
	reported := BackendPromptWorkReported.WithLabelValues(workTestModel, host)

	page.Store(promptWorkPage + `# TYPE vllm:remaining_uncached_prefill_tokens gauge
vllm:remaining_uncached_prefill_tokens{model_name="m",state="running"} 1200
vllm:remaining_uncached_prefill_tokens{model_name="m",state="queued"} 300
`)
	m.scrape(t.Context())
	pending, holds, unusable := m.prompts.pending(time.Now())
	if pending != 1500 || holds != 3 || unusable != "" {
		t.Fatalf("pending %v, holds %v, unusable %q, want 1500, 3 and a figure", pending, holds, unusable)
	}
	if testutil.ToFloat64(tokens) != 1500 || testutil.ToFloat64(reported) != 1 {
		t.Errorf("exported %v tokens, reported %v", testutil.ToFloat64(tokens), testutil.ToFloat64(reported))
	}

	// A sample is as old as the router's question, not as the answer.
	if m.prompts.sampledAt.After(served.Load().(time.Time)) {
		t.Error("a sample is dated after the replica began to answer")
	}

	// What the router forwarded before it asked for a page is in the page.
	m.prompts.charge(700)
	if pending, _, _ := m.prompts.pending(time.Now()); pending != 2200 {
		t.Errorf("%v pending after 700 tokens were forwarded, want 2200", pending)
	}
	m.scrape(t.Context())
	if pending, _, _ := m.prompts.pending(time.Now()); pending != 1500 {
		t.Errorf("%v pending after the next sample, want 1500", pending)
	}

	for name, series := range map[string]string{
		"a page without the figure": "",
		"a figure below zero":       "vllm:remaining_uncached_prefill_tokens{state=\"running\"} 5\nvllm:remaining_uncached_prefill_tokens{state=\"queued\"} -1\n",
		"a figure that is no gauge": "# TYPE vllm:remaining_uncached_prefill_tokens counter\nvllm:remaining_uncached_prefill_tokens 5\n",
	} {
		page.Store(promptWorkPage + "# TYPE vllm:remaining_uncached_prefill_tokens gauge\nvllm:remaining_uncached_prefill_tokens 40\n")
		m.scrape(t.Context())
		if testutil.ToFloat64(reported) != 1 {
			t.Fatalf("%s: no figure before it", name)
		}
		page.Store(promptWorkPage + series)
		m.scrape(t.Context())
		if _, _, unusable := m.prompts.pending(time.Now()); unusable != "unreported" {
			t.Errorf("%s: unusable %q, want unreported", name, unusable)
		}
		if testutil.ToFloat64(reported) != 0 {
			t.Errorf("%s: exported as reported", name)
		}
		if BackendPendingPromptTokens.DeleteLabelValues(workTestModel, host) {
			t.Errorf("%s: a figure is still exported", name)
		}
		// The request counts of the same page stand.
		if tier, waiting := m.tier(&config.OverloadConfig{MaxRequestsWaiting: testQueueLimit}, 0); tier != tierOverloaded || waiting != 1 {
			t.Errorf("%s: tier %v with %v waiting, want the page's queue of 1", name, tier, waiting)
		}
	}

	// Without the setting nothing is exported.
	m.watchPromptWork(false)
	page.Store(promptWorkPage + "vllm:remaining_uncached_prefill_tokens 40\n")
	m.scrape(t.Context())
	if BackendPromptWorkReported.DeleteLabelValues(workTestModel, host) || BackendPendingPromptTokens.DeleteLabelValues(workTestModel, host) {
		t.Error("prompt work is exported for a model that does not place by it")
	}
}

func TestAModelIsPolledForPromptWorkWithoutAnOverloadPolicy(t *testing.T) {
	m := newEnclaveMetrics("unpolled", workTestModel)
	if m.configurePolicies(nil, nil) {
		t.Fatal("a backend without an overload policy is polled")
	}
	m.watchPromptWork(true)
	if !m.configurePolicies(nil, nil) {
		t.Error("a backend of a model placed by prompt work is not polled")
	}
	m.watchPromptWork(false)
	if m.configurePolicies(nil, nil) {
		t.Error("a backend is still polled after the setting was removed")
	}
}

func TestTheSettingOfAModelDecidesWhetherItsReplicasArePolled(t *testing.T) {
	em := &EnclaveManager{
		models: &sync.Map{}, refreshInterval: renewalTestRefresh,
		connect: func(context.Context, string, tinfoil.Trust) (enclaveClient, error) {
			return &stubClient{verified: *testAttestation(time.Now().Add(2*attestationRenewalWindow), time.Now(), "v1.0.0")}, nil
		},
	}
	em.updateConfigURL = t.TempDir() + "/config.yaml"
	cfg := config.Model{Repo: renewalTestRepo, Hostnames: []string{"first.example", "second.example"}}
	reload := func(route *config.CacheRouteConfig) {
		t.Helper()
		cfg.CacheRoute = route
		data, err := yaml.Marshal(config.Config{Models: map[string]config.Model{renewalTestModel: cfg}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(em.updateConfigURL, data, reservationConfigMode); err != nil {
			t.Fatal(err)
		}
		if err := em.sync(); err != nil {
			t.Fatal(err)
		}
	}
	cfg.CacheRoute = &config.CacheRouteConfig{Mode: "enforced", PlaceByPromptWork: true}
	em.addModel(renewalTestModel, cfg)
	model, _ := em.GetModel(renewalTestModel)
	t.Cleanup(func() {
		for _, enclave := range model.Enclaves {
			enclave.shutdown()
		}
	})
	polled := func() int {
		count := 0
		for _, enclave := range model.Enclaves {
			if pollingActive(enclave.metrics) {
				count++
			}
		}
		return count
	}
	// A replica that the router verifies for a model with the setting.
	if err := em.addEnclave(renewalTestModel, "first.example"); err != nil {
		t.Fatal(err)
	}
	if polled() != 1 {
		t.Fatal("a new replica of a model placed by prompt work is not polled")
	}
	for _, step := range []struct {
		name  string
		route *config.CacheRouteConfig
		want  int
	}{
		{"the setting kept, a second replica verified", &config.CacheRouteConfig{Mode: "enforced", PlaceByPromptWork: true}, 2},
		{"the setting removed", &config.CacheRouteConfig{Mode: "enforced"}, 0},
		{"the setting on a shadow pool", &config.CacheRouteConfig{Mode: "shadow", PlaceByPromptWork: true}, 0},
		{"the setting restored", &config.CacheRouteConfig{Mode: "enforced", PlaceByPromptWork: true}, 2},
		{"the cache route removed", nil, 0},
	} {
		reload(step.route)
		if got := polled(); got != step.want {
			t.Errorf("%s: %d replicas polled, want %d", step.name, got, step.want)
		}
	}
}

func TestAModelWithoutTheSettingIsPlacedAsBefore(t *testing.T) {
	em, m := newWorkManager(), newTestModel("a", "b")
	a, b := m.Enclaves["a"], m.Enclaves["b"]
	reports(a, 500_000, 0)
	reports(b, 0, 0)
	for name, route := range map[string]*config.CacheRouteConfig{
		"no cache route":   nil,
		"enforced":         {Mode: "enforced"},
		"shadow, switched": {Mode: "shadow", PlaceByPromptWork: true},
	} {
		work := em.PromptWork(workTestModel, unkeyed(150_000), nil, cacheroute.SettingsFrom(route))
		if work != nil {
			t.Fatalf("%s: the request is placed by prompt work", name)
		}
		if got := placed(t, m, work, "a", "b"); got != "a" {
			t.Errorf("%s: placed on %s, want the cache route's first", name, got)
		}
		work.Forwarded()
		work.Retried(b)
	}
	if pendingOn(t, a) != 500_000 || pendingOn(t, b) != 0 {
		t.Errorf("requests counted as prompt work: %v on a, %v on b", pendingOn(t, a), pendingOn(t, b))
	}
	if got := placed(t, m, em.PromptWork(workTestModel, unkeyed(150_000), nil, workTestSettings), "a", "b"); got != "b" {
		t.Errorf("with the setting: placed on %s, want b", got)
	}
}

func TestPromptWorkPlacesARequestInsideTheTierAndPoolSelectedForIt(t *testing.T) {
	em, m := newWorkManager(), newTieredTestModel()
	sample := func() {
		reports(m.Enclaves["warm"], 60_000, 0)
		reports(m.Enclaves["sibling"], 20_000, 0)
		reports(m.Enclaves["shared"], 0, 0)
		reports(m.Enclaves["other-reserved"], 0, 0)
	}
	place := func(caller Caller, work *PromptWork) string {
		t.Helper()
		sample()
		primary, spill, policy := m.ReservationPools(caller)
		enclave, _, _, _, _ := m.SelectServingByWork(work, []string{"warm", "sibling", "shared"}, true, primary, spill, policy)
		if enclave == nil {
			t.Fatal("no replica selected")
		}
		enclave.ReleaseDispatch()
		return enclave.host
	}
	work := func() *PromptWork { return em.PromptWork(workTestModel, unkeyed(1000), nil, workTestSettings) }
	reserved, public := Caller{OrgID: reservationOverloadOrg}, Caller{}

	if got := place(reserved, nil); got != "warm" {
		t.Fatalf("without the rule a reserved caller is placed on %s", got)
	}
	// The shared replica has no work at all, and is not of the pool that
	// selection chose for a reserved caller while that has room.
	if got := place(reserved, work()); got != "sibling" {
		t.Errorf("a reserved caller is placed on %s, want the reserved replica with less work", got)
	}
	if got := place(public, work()); got != "shared" {
		t.Errorf("a public caller is placed on %s", got)
	}
	// A reserved replica at its running limit leaves the first tier, and
	// the request with it: the other one takes it whatever its work.
	observeCounts(m.Enclaves["sibling"].metrics, 0, runningRequestLimit)
	if got := place(reserved, work()); got != "warm" {
		t.Errorf("with the lighter replica at its running limit: placed on %s, want warm", got)
	}
}
