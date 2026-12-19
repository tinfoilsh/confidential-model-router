package manager

import (
	"context"
	"fmt"
	"math"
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

var workTestSettings = cacheroute.SettingsFrom(&config.CacheRouteConfig{Mode: "enforced", MinPromptBytes: 1, PlaceByPromptWork: "enforce"})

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
		work.Done()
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
		work.Done()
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
	opening.Done()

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
	next.Done()
	// A request of the same size that continues nothing leaves a.
	if got := placed(t, m, em.PromptWork(workTestModel, unkeyed(2316), nil, workTestSettings), "a", "b"); got != "b" {
		t.Errorf("a new request of the same size was placed on %s", got)
	}

	// Another caller's request with the same prompt continues nothing.
	other := cacheroute.ExtractRequest(second, "/v1/chat/completions", "another salt", workTestSettings)
	if stranger := em.PromptWork(workTestModel, other, nil, workTestSettings); stranger.own("a") != 2316 {
		t.Errorf("another caller's request has %v tokens to compute on a, want 2316", stranger.own("a"))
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
			b.metrics.prompts.record(requestCounts{hasWaiting: true, hasRunning: true}, time.Now())
		}, "a", "unreported"},
		{"a replica that was not sampled", func(b *Enclave) {}, "a", "stale"},
		{"a sample of two seconds ago", func(b *Enclave) {
			b.metrics.prompts.record(requestCounts{hasPending: true}, time.Now().Add(-2*time.Second))
		}, "b", "moved"},
		{"a sample of four seconds ago", func(b *Enclave) {
			b.metrics.prompts.record(requestCounts{hasPending: true}, time.Now().Add(-4*time.Second))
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
		work.Done()
		if got := placements("light", tc.outcome) - before; got != 1 {
			t.Errorf("%s: counted %v times as %s", tc.name, got, tc.outcome)
		}
	}
}

func TestAForwardedRequestCountsUntilItsReplicaIsTakenToReportIt(t *testing.T) {
	em, m := newWorkManager(), newTestModel("a", "b")
	a, b := m.Enclaves["a"], m.Enclaves["b"]
	reports(a, 20_000, 0)
	reports(b, 0, 0)
	request := func() *PromptWork { return em.PromptWork(workTestModel, unkeyed(15_000), nil, workTestSettings) }
	// The first leaves a for b, 20,000 lower. With it b is only 5,000
	// lower, and the second stays.
	before := time.Now()
	first, second := request(), request()
	if onFirst, onSecond := placed(t, m, first, "a", "b"), placed(t, m, second, "a", "b"); onFirst != "b" || onSecond != "a" {
		t.Fatalf("two requests placed on %s and %s, want b and a", onFirst, onSecond)
	}
	after := time.Now()
	if pendingOn(t, a) != 35_000 || pendingOn(t, b) != 15_000 {
		t.Fatalf("pending: %v on a, %v on b, want 35000 and 15000", pendingOn(t, a), pendingOn(t, b))
	}

	// A page that the router asks for just after it forwarded the request
	// does not hold it: the engine has not queued it yet. The request
	// counts beside the page, up to the hold time after it was forwarded.
	page := func(pending float64) requestCounts { return requestCounts{pending: pending, hasPending: true} }
	b.metrics.prompts.record(page(0), before.Add(300*time.Millisecond))
	if pending, _, _ := b.metrics.prompts.pending(before.Add(300 * time.Millisecond)); pending != 15_000 {
		t.Errorf("a page asked for 300 ms after the request: %v pending on b, want 15000", pending)
	}
	// A page asked for the hold time after is taken to hold the request.
	b.metrics.prompts.record(page(14_000), after.Add(2*time.Second))
	if pending, _, _ := b.metrics.prompts.pending(after.Add(2 * time.Second)); pending != 14_000 {
		t.Errorf("a page asked for 2 s after the request: %v pending on b, want 14000", pending)
	}
	// The hold time is two seconds, to the nanosecond.
	var load promptLoad
	held, forwardedAt := &PromptWork{}, time.Now()
	load.charge(held, 400_000, forwardedAt)
	for _, tc := range []struct {
		asked time.Duration
		want  float64
	}{
		{2*time.Second - time.Nanosecond, 400_000},
		{2 * time.Second, 0},
	} {
		load.record(page(0), forwardedAt.Add(tc.asked))
		if pending, _, _ := load.pending(forwardedAt.Add(tc.asked)); pending != tc.want {
			t.Errorf("a page asked for %v after a request of 400,000 tokens: %v pending, want %v", tc.asked, pending, tc.want)
		}
	}

	// The second request is still counted on a, and no longer once its
	// replica has computed its prompt.
	reports(a, 20_000, 0)
	if got := pendingOn(t, a); got != 35_000 {
		t.Fatalf("%v pending on a with a request in flight, want 35000", got)
	}
	second.Computed()
	if got := pendingOn(t, a); got != 20_000 {
		t.Errorf("%v pending on a after its request was computed, want 20000", got)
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

func TestTheLoadCapBoundsWhereARequestMovesForPromptWork(t *testing.T) {
	em, m := newWorkManager(), newTestModel("a", "b", "c")
	a, b, c := m.Enclaves["a"], m.Enclaves["b"], m.Enclaves["c"]
	loadCap := 2
	capped := &config.CacheRouteConfig{Mode: "enforced", MaxInflightDelta: &loadCap, PlaceByPromptWork: "enforce"}
	for _, tc := range []struct {
		name     string
		route    *config.CacheRouteConfig
		inflight int64
		want     string
	}{
		{"a replica over the cap", capped, 3, "c"},
		{"a replica at the cap", capped, 2, "b"},
		{"no cap", &config.CacheRouteConfig{Mode: "enforced", PlaceByPromptWork: "enforce"}, 3, "b"},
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
		work.Done()
	}

	// The replica that selection chose keeps the request, over the cap or
	// not, while none that the cap accepts is better.
	b.inflight.Store(3)
	work := em.PromptWork(workTestModel, unkeyed(1000), nil, workTestSettings)
	if got := work.place(b, []*Enclave{a, b, c}, nil, loadCap, time.Now()); got != b {
		t.Errorf("a request left the replica chosen for it, which had the least prompt work, for %s", got.host)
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

func TestTheSharedPrefixOfAKeyIsLearnedFromUsage(t *testing.T) {
	k := newWorkKey(t, workTestSettings, "a", "b")
	first := k.shadow.Decide(workTestModel, k.opening("q"), k.pool, k.settings).Spread()[0]
	other := "a"
	if first == "a" {
		other = "b"
	}
	order := []string{first, other}

	// Before a response tells what the key's replica has cached, a request
	// is taken to compute its whole prompt there.
	opening := k.work(k.opening("q"))
	if opening.own(first) != 2008 || opening.own(other) != 2008 {
		t.Fatalf("with nothing learned: %v on the key's replica, %v on the other, want 2008 on both", opening.own(first), opening.own(other))
	}
	if got := k.serve(opening, nil, order, cachedUsage(2000, 1500)); got != first {
		t.Fatalf("on an idle pool a request went to %s, not to its key's %s", got, first)
	}

	// Three quarters of that prompt were cached, 1506 tokens of the
	// router's estimate: the next conversation of the key has 502 to
	// compute on the key's replica and stays with 9,000 pending there,
	// 9,502 against 2,008.
	second := k.work(k.opening("r"))
	if second.own(first) != 502 || second.own(other) != 2008 {
		t.Fatalf("with a prefix of 1506: %v on the key's replica, %v on the other, want 502 and 2008", second.own(first), second.own(other))
	}
	if got := k.serve(second, map[string]float64{first: 9_000}, order, cachedUsage(2000, 500)); got != first {
		t.Errorf("a first turn left its key's replica, which has most of its prompt cached, for %s", got)
	}

	// The mean moves a fifth of the way to each response: 1305.2 tokens. It
	// is a length: a prompt twice as long has that much cached, no more.
	if got := k.work(k.opening("t")).own(first); got != 702 {
		t.Fatalf("with a prefix of 1305.2: %v on the key's replica, want 702", got)
	}
	// 16,032 bytes of text.
	long := k.work(k.request(map[string]any{"role": "user", "content": strings.Repeat("l", 12_000)}))
	if long.own(first) != 2702 || long.own(other) != 4008 {
		t.Errorf("a prompt of 4008 tokens: %v on the key's replica, %v on the other, want 2702 and 4008", long.own(first), long.own(other))
	}

	// Responses that tell nothing of the key's shared prefix leave the
	// mean: one to a request that continues another, one to a later turn,
	// one from a replica that the key is not spread over, one to a prompt
	// that was sent before, one without cached tokens, one without prompt
	// tokens.
	prefix := func() float64 { return k.work(k.opening("u")).prefix }
	k.serve(k.work(k.opening("t")), nil, order, cachedUsage(2000, 0))
	if got := prefix(); !(math.Abs(got-1044.16) <= 1e-6) {
		t.Fatalf("after a response with nothing cached the prefix is %v, want 1044.16", got)
	}
	answer := map[string]any{"role": "assistant", "content": "an answer"}
	continuing := k.work(k.request(map[string]any{"role": "user", "content": strings.Repeat("t", 4000)}, answer))
	if !continuing.continued {
		t.Fatal("the next turn of a request that was served continues nothing")
	}
	k.serve(continuing, nil, order, cachedUsage(2000, 2000))
	k.serve(k.work(k.request(map[string]any{"role": "user", "content": strings.Repeat("m", 4000)}, answer)), nil, order, cachedUsage(2000, 2000))
	if got := k.serve(k.work(k.opening("v")), map[string]float64{first: 500_000}, order, cachedUsage(2000, 2000)); got != other {
		t.Fatalf("a request went to %s with 500,000 tokens pending there", got)
	}
	k.serve(k.work(k.opening("v")), nil, order, cachedUsage(2000, 2000))
	k.serve(k.work(k.opening("w")), nil, order, &tokencount.Usage{PromptTokens: 2000})
	k.serve(k.work(k.opening("x")), nil, order, &tokencount.Usage{PromptTokensDetails: &tokencount.PromptTokensDetails{}})
	if got := prefix(); !(math.Abs(got-1044.16) <= 1e-6) {
		t.Errorf("the prefix is %v after responses that tell nothing of it, want 1044.16", got)
	}

	// A prompt that is all cached still counts for the least, and another
	// caller's key has a prefix of its own.
	for _, letter := range "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789" {
		k.serve(k.work(k.opening(string(letter))), nil, order, cachedUsage(2000, 2000))
	}
	if got := k.work(k.opening("z")).own(first); got != 16 {
		t.Errorf("with everything cached: %v on the key's replica, want 16", got)
	}
	stranger := cacheroute.ExtractRequest(map[string]any{"messages": []any{workKeySystem, map[string]any{"role": "user", "content": strings.Repeat("q", 4000)}}}, "/v1/chat/completions", "another salt", k.settings)
	if got := k.work(stranger); got.own("a") != 2008 || got.own("b") != 2008 {
		t.Errorf("another caller's request has %v on a and %v on b to compute, want 2008 on both", got.own("a"), got.own("b"))
	}
}

func TestAConversationThatMovedStaysOnTheReplicaThatHoldsIt(t *testing.T) {
	k := newWorkKey(t, workTestSettings, "a", "b")
	first := k.shadow.Decide(workTestModel, k.opening("q"), k.pool, k.settings).Spread()[0]
	moved := "a"
	if first == "a" {
		moved = "b"
	}
	order := []string{first, moved}
	// The key's first replica has 95 of 100 tokens of a first turn cached:
	// a shared prefix of 1907 tokens.
	k.serve(k.work(k.opening("q")), nil, order, cachedUsage(2000, 1900))

	// A conversation of 84,032 bytes of text, 21,008 tokens, opens while
	// the key's replica is busy, and moves.
	question := map[string]any{"role": "user", "content": strings.Repeat("c", 80_000)}
	if got := k.serve(k.work(k.request(question)), map[string]float64{first: 500_000}, order, nil); got != moved {
		t.Fatalf("a conversation opened on %s with 500,000 tokens pending there", got)
	}

	// Its next turn has 308 tokens more. The replica that holds it has them
	// to compute; the key's first replica holds the shared prefix alone,
	// and has 19,408 to compute.
	next := k.work(k.request(question,
		map[string]any{"role": "assistant", "content": strings.Repeat("a", 400)},
		map[string]any{"role": "user", "content": strings.Repeat("r", 800)}))
	if next.own(moved) != 308 || next.own(first) != 19_408 {
		t.Fatalf("the next turn has %v on the replica that holds it and %v on the key's first to compute, want 308 and 19408", next.own(moved), next.own(first))
	}
	// With 5,000 tokens pending where it is, it stays there.
	if got := k.serve(next, map[string]float64{moved: 5_000}, order, nil); got != moved {
		t.Errorf("a conversation left the replica that holds it for %s, which holds the shared prefix alone", got)
	}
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
	settings := cacheroute.SettingsFrom(&config.CacheRouteConfig{Mode: "enforced", MinPromptBytes: 1, SplitThresholdRPM: 2, PlaceByPromptWork: "enforce"})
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
		{"the placement enforced", &config.CacheRouteConfig{Mode: "enforced", PlaceByPromptWork: "enforce"}, 2},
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
		work.Done()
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

func TestAConversationLeavesTheReplicaItsKeyStaysOnOnlyForMuchLessPromptWork(t *testing.T) {
	k, home, stayed, later := newStayedConversation(t, "enforce")
	kept, moved := placements("light", "kept"), placements("light", "moved")
	if next := k.work(later(1)); next.own(stayed) != 308 || next.own(home) != 21_316 {
		t.Fatalf("the next turn has %v on the replica that its key stays on and %v on its key's home to compute, want 308 and 21316", next.own(stayed), next.own(home))
	}
	// With 15,000 tokens pending where its key stays, the turn stays: its
	// key's home has all of its prompt to compute, 6,008 tokens more. A turn
	// that the router has no record of is taken to be where its key stays,
	// and stays too.
	for _, lost := range []bool{false, true} {
		if lost {
			k.em.prompts = newPromptMemory(promptsKept)
		}
		if got := k.routed(later(1), map[string]float64{stayed: 15_000}); got != stayed {
			t.Errorf("record lost %t: a turn went to %s and not to %s, where its key stays", lost, got, stayed)
		}
	}
	if kept, moved = placements("light", "kept")-kept, placements("light", "moved")-moved; kept != 2 || moved != 0 {
		t.Errorf("two turns that stayed: %v counted as kept and %v as moved", kept, moved)
	}
	// With 500,000 tokens pending there, the next turn leaves for its key's
	// home.
	moved = placements("light", "moved")
	if got := k.routed(later(2), map[string]float64{stayed: 500_000}); got != home {
		t.Errorf("a turn went to %s with 500,000 tokens pending there, not to its key's home %s", got, home)
	}
	if got := placements("light", "moved") - moved; got != 1 {
		t.Errorf("a turn that left the replica its key stays on was counted %v times as moved", got)
	}
}
