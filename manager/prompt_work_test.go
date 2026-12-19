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
	"github.com/tinfoilsh/confidential-model-router/tokencount"
)

const workTestModel = "test-model"

var workTestSettings = cacheroute.SettingsFrom(&config.CacheRouteConfig{Mode: "enforced", MinPromptBytes: 1, PlaceByPromptWork: "observe"})

func newWorkManager() *EnclaveManager {
	return &EnclaveManager{prompts: newPromptMemory(promptsKept)}
}

// reports gives e a fresh sample of its metrics page: an engine with pending
// prompt tokens to compute that holds requests.
func reports(e *Enclave, pending, holds float64) {
	counts := requestCounts{running: holds, hasRunning: true, hasWaiting: true, pending: pending, hasPending: true}
	e.metrics.prompts.record(counts, time.Now())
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
// and returns its host. The request stays prompt work of the replica until
// work.Done.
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

func TestARequestThatEndsIsNoPromptWorkOfItsReplica(t *testing.T) {
	em, m := newWorkManager(), newTestModel("a", "b")
	a, b := m.Enclaves["a"], m.Enclaves["b"]
	reports(a, 0, 0)
	reports(b, 0, 0)
	work := em.PromptWork(workTestModel, unkeyed(5000), nil, workTestSettings)
	if got := placed(t, m, work, "a", "b"); got != "a" {
		t.Fatalf("placed on %s", got)
	}
	// Sent again to b: a has none of its work.
	work.Retried(b)
	if pendingOn(t, a) != 0 || pendingOn(t, b) != 5000 {
		t.Fatalf("after a retry on b: %v pending on a, %v on b, want 0 and 5000", pendingOn(t, a), pendingOn(t, b))
	}
	work.Done()
	work.Done()
	if pendingOn(t, a) != 0 || pendingOn(t, b) != 0 {
		t.Errorf("after the request ended: %v pending on a, %v on b", pendingOn(t, a), pendingOn(t, b))
	}

	// One request counts for no more than the longest prompt a model takes.
	oversized := em.PromptWork(workTestModel, unkeyed(16_000_000), nil, workTestSettings)
	placed(t, m, oversized, "a", "b")
	if got := pendingOn(t, a) + pendingOn(t, b); got != 1_048_576 {
		t.Errorf("a request of 16,000,000 estimated tokens counts for %v, want 1048576", got)
	}
	oversized.Done()
}

func TestARetriedRequestIsRememberedOnTheReplicaThatServesIt(t *testing.T) {
	em, m := newWorkManager(), newTestModel("a", "b")
	reports(m.Enclaves["a"], 0, 0)
	reports(m.Enclaves["b"], 0, 0)
	request := func(turns ...uint64) *PromptWork {
		req := &cacheroute.Request{Outcome: cacheroute.OutcomeKeyed, Key: cacheroute.Key{1}, PromptTokens: 5000, Turns: turns}
		return em.PromptWork(workTestModel, req, nil, workTestSettings)
	}
	work := request(7)
	if got := placed(t, m, work, "a", "b"); got != "a" {
		t.Fatalf("placed on %s", got)
	}
	work.Forwarded()
	work.Retried(m.Enclaves["b"])
	work.Done()
	if next := request(7, 8); next.own("b") != 16 || next.own("a") != 5000 {
		t.Errorf("the next turn has %v on b and %v on a to compute, want 16 and 5000", next.own("b"), next.own("a"))
	}
}

// workKey is the pool, the shadow and the prompts of one routing key in the
// tests of what a request has cached: every prompt opens with the same
// system prompt, which is all of the key.
type workKey struct {
	t        *testing.T
	em       *EnclaveManager
	m        *Model
	shadow   *cacheroute.Shadow
	pool     cacheroute.Pool
	settings cacheroute.Settings
}

func newWorkKey(t *testing.T, settings cacheroute.Settings, hosts ...string) *workKey {
	shadow := cacheroute.NewShadow(prometheus.NewRegistry(), cacheroute.WithNowFunc(func() time.Time { return time.Unix(1_800_000_000, 0) }))
	t.Cleanup(shadow.Close)
	k := &workKey{t: t, em: newWorkManager(), m: newTestModel(hosts...), shadow: shadow, pool: cacheroute.Pool{Size: len(hosts)}, settings: settings}
	for _, host := range hosts {
		k.pool.Candidates = append(k.pool.Candidates, cacheroute.Candidate{Host: host})
	}
	return k
}

var workKeySystem = map[string]any{"role": "system", "content": strings.Repeat("s", 4000)}

// request reads a prompt of the key: the system prompt and messages.
func (k *workKey) request(messages ...any) *cacheroute.Request {
	body := map[string]any{"messages": append([]any{workKeySystem}, messages...)}
	return cacheroute.ExtractRequest(body, "/v1/chat/completions", "salt", k.settings)
}

// opening reads a first turn of 4000 bytes of the letter given: with the
// system prompt 8032 bytes of text, 2008 tokens.
func (k *workKey) opening(letter string) *cacheroute.Request {
	return k.request(map[string]any{"role": "user", "content": strings.Repeat(letter, 4000)})
}

func (k *workKey) work(req *cacheroute.Request) *PromptWork {
	return k.em.PromptWork(workTestModel, req, k.shadow.Decide(workTestModel, req, k.pool, k.settings), k.settings)
}

// serve places w with the pending tokens given by host and the cache
// route's order, forwards it, takes the usage of its response and ends it.
// It returns the replica that took it.
func (k *workKey) serve(w *PromptWork, pending map[string]float64, order []string, usage *tokencount.Usage) string {
	k.t.Helper()
	for host, enclave := range k.m.Enclaves {
		reports(enclave, pending[host], 0)
	}
	host := placed(k.t, k.m, w, order...)
	w.Forwarded()
	if usage != nil {
		w.learn(usage)
	}
	w.Done()
	return host
}

func cachedUsage(prompt, cached int) *tokencount.Usage {
	return &tokencount.Usage{PromptTokens: prompt, PromptTokensDetails: &tokencount.PromptTokensDetails{CachedTokens: cached}}
}

func TestALaterTurnWithoutARecordIsTakenToBeOnItsKeysFirstReplica(t *testing.T) {
	k := newWorkKey(t, workTestSettings, "a", "b")
	first := k.shadow.Decide(workTestModel, k.opening("q"), k.pool, k.settings).Spread()[0]
	other := "a"
	if first == "a" {
		other = "b"
	}
	order := []string{first, other}
	// A conversation of 440,032 bytes of text, 110,008 tokens, is served on
	// its key's first replica.
	question := map[string]any{"role": "user", "content": strings.Repeat("c", 436_000)}
	if got := k.serve(k.work(k.request(question)), nil, order, nil); got != first {
		t.Fatalf("a conversation opened on %s on an idle pool", got)
	}
	later := k.request(question,
		map[string]any{"role": "assistant", "content": strings.Repeat("a", 400)},
		map[string]any{"role": "user", "content": strings.Repeat("r", 800)})
	if recorded := k.work(later); recorded.own(first) != 308 {
		t.Fatalf("with a record the next turn has %v to compute on its replica, want 308", recorded.own(first))
	}

	// The router forgets what it forwarded. The next turn holds an answer
	// of the model: its earlier turns are taken to be where its key sends
	// them, and it has the 203 tokens after that answer to compute there.
	k.em.prompts = newPromptMemory(promptsKept)
	forgotten := k.work(later)
	if forgotten.continued || forgotten.own(first) != 203 || forgotten.own(other) != 110_316 {
		t.Fatalf("without a record the next turn has %v on its key's first replica and %v on the other, want 203 and 110316", forgotten.own(first), forgotten.own(other))
	}
	// It is no heavy request, and stays although its replica holds a
	// request more than the other.
	for host, enclave := range k.m.Enclaves {
		reports(enclave, 0, map[string]float64{first: 1}[host])
	}
	enclave, _, _, _, _ := k.m.SelectServingByWork(forgotten, order, true, nil, nil, k.m.Overload)
	if enclave.host != first || forgotten.heavy {
		t.Errorf("a later turn of 110,316 tokens went to %s, heavy %t, want its warm replica %s", enclave.host, forgotten.heavy, first)
	}
	enclave.ReleaseDispatch()
	forgotten.Done()

	// A first turn of that size has no earlier turn anywhere.
	if opening := k.work(k.request(map[string]any{"role": "user", "content": strings.Repeat("d", 436_000)})); opening.own(first) != 110_008 {
		t.Errorf("a first turn has %v to compute on its key's first replica, want 110008", opening.own(first))
	}
}

func TestAKeyThatIsSpreadHasItsPrefixOnEveryReplicaOfItsSpread(t *testing.T) {
	settings := cacheroute.SettingsFrom(&config.CacheRouteConfig{Mode: "enforced", MinPromptBytes: 1, SplitThresholdRPM: 2, PlaceByPromptWork: "observe"})
	k := newWorkKey(t, settings, "a", "b", "c")
	// Three requests of the key in a minute, at two a replica, spread it
	// over two replicas.
	opening := k.opening("q")
	for range 3 {
		k.shadow.ObserveLanding(workTestModel, opening, k.shadow.Decide(workTestModel, opening, k.pool, settings), "a", settings)
	}
	spread := k.shadow.Decide(workTestModel, opening, k.pool, settings).Spread()
	if len(spread) != 2 {
		t.Fatalf("the key is spread over %v, want two replicas", spread)
	}
	var outside string
	for host := range k.m.Enclaves {
		if host != spread[0] && host != spread[1] {
			outside = host
		}
	}
	order := []string{spread[1], spread[0], outside}

	// A response of the second replica of the spread tells the prefix too.
	if got := k.serve(k.work(k.opening("q")), nil, order, cachedUsage(2000, 1500)); got != spread[1] {
		t.Fatalf("on an idle pool a request went to %s, not to the cache route's %s", got, spread[1])
	}
	next := k.work(k.opening("r"))
	if next.own(spread[0]) != 502 || next.own(spread[1]) != 502 || next.own(outside) != 2008 {
		t.Fatalf("a first turn has %v and %v on the replicas of its spread and %v outside, want 502, 502 and 2008", next.own(spread[0]), next.own(spread[1]), next.own(outside))
	}
	// Neither replica of the spread draws the request from the other.
	if got := k.serve(next, nil, order, nil); got != spread[1] {
		t.Errorf("a first turn left the replica of its spread that the cache route chose for %s", got)
	}
}

func TestTheRouterRemembersTheLatestPromptsAndPrefixesAndNoMore(t *testing.T) {
	em := &EnclaveManager{prompts: newPromptMemory(2)}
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
	if got := len(em.prompts.turns.entries); got != 2 {
		t.Errorf("%d prompts remembered, want 2", got)
	}

	// A third key's shared prefix pushes out the one learned first.
	for key := byte(1); key <= 3; key++ {
		learner := request(key)
		learner.learns = true
		learner.learn(&tokencount.Usage{PromptTokens: 100, PromptTokensDetails: &tokencount.PromptTokensDetails{CachedTokens: 50}})
	}
	if request(1).prefix != 0 || request(2).prefix != 2500 || request(3).prefix != 2500 {
		t.Errorf("prefixes of three keys with room for two: %v, %v, %v, want 0, 2500 and 2500", request(1).prefix, request(2).prefix, request(3).prefix)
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

	// A request that the router just forwarded is not in the page that it
	// asks for next: it stays counted beside the page.
	forwarded := &PromptWork{}
	m.prompts.charge(forwarded, 700, time.Now())
	m.scrape(t.Context())
	if pending, _, _ := m.prompts.pending(time.Now()); pending != 2200 {
		t.Errorf("%v pending with 700 tokens just forwarded, want 2200", pending)
	}
	m.prompts.release(forwarded)

	const running, queued = "vllm:remaining_uncached_prefill_tokens{state=\"running\"} ", "vllm:remaining_uncached_prefill_tokens{state=\"queued\"} "
	for name, series := range map[string]string{
		"a page without the figure":          "",
		"a figure below zero":                running + "5\n" + queued + "-1\n",
		"a figure that is no number":         running + "NaN\n" + queued + "1\n",
		"a figure that is no gauge":          "# TYPE vllm:remaining_uncached_prefill_tokens counter\n" + running + "5\n" + queued + "1\n",
		"a series that comes twice":          running + "5\n" + queued + "1\n" + running + "5\n" + queued + "1\n",
		"only the running requests":          running + "5\n",
		"only the queued requests":           queued + "5\n",
		"a state that is not known":          running + "5\n" + queued + "1\n" + "vllm:remaining_uncached_prefill_tokens{state=\"paused\"} 7\n",
		"a series without a state":           "vllm:remaining_uncached_prefill_tokens 5\n",
		"two engines, one without its queue": "vllm:remaining_uncached_prefill_tokens{engine=\"0\",state=\"running\"} 5\nvllm:remaining_uncached_prefill_tokens{engine=\"0\",state=\"queued\"} 1\nvllm:remaining_uncached_prefill_tokens{engine=\"1\",state=\"running\"} 5\n",
		"two engines, each with one state":   "vllm:remaining_uncached_prefill_tokens{engine=\"0\",state=\"running\"} 5\nvllm:remaining_uncached_prefill_tokens{engine=\"1\",state=\"queued\"} 1\n",
	} {
		page.Store(promptWorkPage + "# TYPE vllm:remaining_uncached_prefill_tokens gauge\n" + running + "30\n" + queued + "10\n")
		m.scrape(t.Context())
		if pending, _, unusable := m.prompts.pending(time.Now()); pending != 40 || unusable != "" {
			t.Fatalf("%s: pending %v, unusable %q before it, want 40 and a figure", name, pending, unusable)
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

	// Two engines that each report both states are summed.
	page.Store(promptWorkPage + "vllm:remaining_uncached_prefill_tokens{engine=\"0\",state=\"running\"} 5\nvllm:remaining_uncached_prefill_tokens{engine=\"0\",state=\"queued\"} 1\nvllm:remaining_uncached_prefill_tokens{engine=\"1\",state=\"running\"} 7\nvllm:remaining_uncached_prefill_tokens{engine=\"1\",state=\"queued\"} 2\n")
	m.scrape(t.Context())
	if pending, _, unusable := m.prompts.pending(time.Now()); pending != 15 || unusable != "" {
		t.Errorf("two engines with both states: pending %v, unusable %q, want 15 and a figure", pending, unusable)
	}

	// Without the setting nothing is exported.
	m.watchPromptWork(false)
	page.Store(promptWorkPage + running + "30\n" + queued + "10\n")
	m.scrape(t.Context())
	if BackendPromptWorkReported.DeleteLabelValues(workTestModel, host) || BackendPendingPromptTokens.DeleteLabelValues(workTestModel, host) {
		t.Error("prompt work is exported for a model that does not place by it")
	}
}

func TestAPollThatFailsGivesAReplicaNoFigure(t *testing.T) {
	const good = "vllm:num_requests_waiting 0\nvllm:remaining_uncached_prefill_tokens{state=\"running\"} 30\nvllm:remaining_uncached_prefill_tokens{state=\"queued\"} 10\n"
	var mode atomic.Value
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case "refuses":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "hangs":
			<-r.Context().Done()
			return
		}
		fmt.Fprint(w, good)
	}))
	defer server.Close()
	for _, failure := range []string{"refuses", "hangs"} {
		host := failure + "." + strings.TrimPrefix(server.URL, "https://")
		m := newTestMetrics(strings.TrimPrefix(server.URL, "https://"), &config.OverloadConfig{MaxRequestsWaiting: testQueueLimit})
		m.model = host
		m.client = server.Client()
		m.client.Timeout = 50 * time.Millisecond
		m.watchPromptWork(true)
		reported := BackendPromptWorkReported.WithLabelValues(m.model, m.host)

		// A replica that was only ever polled in vain has no figure.
		mode.Store(failure)
		m.scrape(t.Context())
		if _, _, unusable := m.prompts.pending(time.Now()); unusable != "stale" || testutil.ToFloat64(reported) != 0 {
			t.Errorf("a replica that %s: unusable %q, exported as reported %v", failure, unusable, testutil.ToFloat64(reported))
		}

		// After a poll that it answered, a poll in vain renews nothing: the
		// figure keeps its age and is gone when that passes the bound.
		mode.Store("answers")
		m.scrape(t.Context())
		sampled := m.prompts.sampledAt
		if pending, _, unusable := m.prompts.pending(time.Now()); pending != 40 || unusable != "" {
			t.Fatalf("a replica that answers: pending %v, unusable %q", pending, unusable)
		}
		mode.Store(failure)
		m.scrape(t.Context())
		if !m.prompts.sampledAt.Equal(sampled) {
			t.Errorf("a poll of a replica that %s renewed its figure", failure)
		}
		if _, _, unusable := m.prompts.pending(sampled.Add(3*time.Second + time.Nanosecond)); unusable != "stale" {
			t.Errorf("a replica that %s: unusable %q past the bound, want stale", failure, unusable)
		}
		m.watchPromptWork(false)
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
	cfg.CacheRoute = &config.CacheRouteConfig{Mode: "enforced", PlaceByPromptWork: "observe"}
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
		{"the setting kept, a second replica verified", &config.CacheRouteConfig{Mode: "enforced", PlaceByPromptWork: "observe"}, 2},
		{"the setting removed", &config.CacheRouteConfig{Mode: "enforced"}, 0},
		{"the setting on a shadow pool", &config.CacheRouteConfig{Mode: "shadow", PlaceByPromptWork: "observe"}, 0},
		{"the setting restored", &config.CacheRouteConfig{Mode: "enforced", PlaceByPromptWork: "observe"}, 2},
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
		"shadow, switched": {Mode: "shadow", PlaceByPromptWork: "observe"},
		"an unknown value": {Mode: "enforced", PlaceByPromptWork: "true"},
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
		work.learn(&tokencount.Usage{PromptTokens: 1})
		work.Computed()
		work.Done()
	}
	if pendingOn(t, a) != 500_000 || pendingOn(t, b) != 0 {
		t.Errorf("requests counted as prompt work: %v on a, %v on b", pendingOn(t, a), pendingOn(t, b))
	}
}
