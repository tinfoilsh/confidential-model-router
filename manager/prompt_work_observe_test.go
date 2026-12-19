package manager

import (
	"math"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/tinfoilsh/confidential-model-router/cacheroute"
	"github.com/tinfoilsh/confidential-model-router/config"
)

// workObserveSettings are the settings of a model that observes where prompt
// work places its requests.
var workObserveSettings = cacheroute.SettingsFrom(&config.CacheRouteConfig{Mode: "enforced", MinPromptBytes: 1, PlaceByPromptWork: "observe"})

const (
	// observedSelections is how many requests the compared sequence
	// selects, and the two seeds are of the generator that draws the load
	// and the request of each.
	observedSelections = 500
	observedSeedHigh   = 20261219
	observedSeedLow    = 580
	// observedLoadCap is the load cap of the compared models, and
	// observedMostInflight the most requests that a replica holds: with a
	// different count on every replica, selection has one answer.
	observedLoadCap      = 2
	observedMostInflight = 6
	// observedDraws is how many requests without a routing order are
	// selected: enough for selection to draw every replica.
	observedDraws = 64
)

// observedPlacements is the requests counted for the test model, by outcome.
func observedPlacements(outcome string) float64 {
	return placements("light", outcome) + placements("heavy", outcome)
}

func TestObservingPromptWorkLeavesEveryRequestOnTheReplicaSelectionChose(t *testing.T) {
	em := newWorkManager()
	hosts := []string{"a", "b", "c"}
	loadCap := observedLoadCap
	plain, observed := newTestModel(hosts...), newTestModel(hosts...)
	plain.CacheRoute = &config.CacheRouteConfig{Mode: "enforced", MaxInflightDelta: &loadCap}
	observed.CacheRoute = &config.CacheRouteConfig{Mode: "enforced", MaxInflightDelta: &loadCap, PlaceByPromptWork: "observe"}
	kept, wouldMove := observedPlacements("kept"), observedPlacements("would_move")

	// The same requests under the same load on both models: a routing order,
	// replicas that each hold another count of requests, of which one may
	// have a full queue, and on the observed model prompt work that often
	// places the request elsewhere.
	draw := rand.New(rand.NewPCG(observedSeedHigh, observedSeedLow))
	pendings, sizes := []float64{0, 20_000, 400_000}, []int{1000, 150_000}
	for step := range observedSelections {
		order := make([]string, len(hosts))
		for i, host := range draw.Perm(len(hosts)) {
			order[i] = hosts[host]
		}
		inflight := draw.Perm(observedMostInflight + 1)
		queued := draw.IntN(len(hosts) + 1)
		for i, host := range hosts {
			waiting := 0.0
			if i == queued {
				waiting = testQueueLimit
			}
			for _, m := range []*Model{plain, observed} {
				m.Enclaves[host].inflight.Store(int64(inflight[i]))
				observe(m.Enclaves[host].metrics, waiting)
			}
			reports(observed.Enclaves[host], pendings[draw.IntN(len(pendings))], 0)
		}
		work := em.PromptWork(workTestModel, unkeyed(sizes[draw.IntN(len(sizes))]), nil, workObserveSettings)

		want, _, wantOverloaded, _, _ := plain.SelectServing(order, true, nil, nil, plain.Overload)
		got, _, gotOverloaded, _, _ := observed.SelectServingByWork(work, order, true, nil, nil, observed.Overload)
		if want == nil || got == nil {
			t.Fatalf("selection %d: no replica selected", step)
		}
		if got.host != want.host || gotOverloaded != wantOverloaded {
			t.Fatalf("selection %d in the order %v: sent to %s (overloaded %t) with the setting, to %s (overloaded %t) without", step, order, got.host, gotOverloaded, want.host, wantOverloaded)
		}
		// The request counts as prompt work of the replica that it is sent
		// to, and of no other.
		for host, enclave := range observed.Enclaves {
			if counted := enclave.metrics.prompts.counted(); (counted != 0) != (host == got.host) {
				t.Fatalf("selection %d: %v tokens count on %s for a request sent to %s", step, counted, host, got.host)
			}
		}
		want.ReleaseDispatch()
		got.ReleaseDispatch()
		work.Forwarded()
		work.Done()
	}
	kept, wouldMove = observedPlacements("kept")-kept, observedPlacements("would_move")-wouldMove
	if kept == 0 || wouldMove == 0 || kept+wouldMove != observedSelections {
		t.Errorf("of %d requests, %v were counted as kept and %v as ones that would move", observedSelections, kept, wouldMove)
	}

	// Selection draws the replica of a request without a routing order, so
	// that two models cannot be compared. Prompt work places every such
	// request on c: one that is sent elsewhere counts as one that would
	// move, and one that selection drew c for as kept.
	idle := newTestModel(hosts...)
	sent := map[string]float64{}
	kept, wouldMove = observedPlacements("kept"), observedPlacements("would_move")
	for range observedDraws {
		reports(idle.Enclaves["a"], 400_000, 0)
		reports(idle.Enclaves["b"], 400_000, 0)
		reports(idle.Enclaves["c"], 0, 0)
		work := em.PromptWork(workTestModel, unkeyed(1000), nil, workObserveSettings)
		sent[placed(t, idle, work)]++
		work.Forwarded()
		work.Done()
	}
	kept, wouldMove = observedPlacements("kept")-kept, observedPlacements("would_move")-wouldMove
	if sent["a"] == 0 || sent["b"] == 0 || kept != sent["c"] || wouldMove != sent["a"]+sent["b"] {
		t.Errorf("requests without an order were sent to %v, with %v counted as kept and %v as ones that would move", sent, kept, wouldMove)
	}
}

func TestARequestCountsAsOneThatWouldMoveOnlyForMuchLessPromptWork(t *testing.T) {
	em := newWorkManager()
	loadCap := observedLoadCap
	capped := &config.CacheRouteConfig{Mode: "enforced", MaxInflightDelta: &loadCap, PlaceByPromptWork: "observe"}
	fresh := func(pending float64) func(*Enclave) {
		return func(e *Enclave) { reports(e, pending, 0) }
	}
	sampled := func(counts requestCounts, ago time.Duration) func(*Enclave) {
		return func(e *Enclave) { e.metrics.prompts.record(counts, time.Now().Add(-ago)) }
	}
	// Every request is sent to a, the first of its routing order. a's engine
	// reports pending tokens and holds requests, and the router holds
	// aInflight requests on a and bInflight on b.
	for _, tc := range []struct {
		name                 string
		tokens               int
		pending, holds       float64
		aInflight, bInflight int64
		b                    func(*Enclave)
		route                *config.CacheRouteConfig
		size, outcome        string
	}{
		{name: "b lower by the margin", tokens: 1000, pending: 8192, b: fresh(0), size: "light", outcome: "kept"},
		{name: "b lower by more than the margin", tokens: 1000, pending: 8193, b: fresh(0), size: "light", outcome: "would_move"},
		{name: "under the heavy threshold, an engine that holds requests", tokens: 99_999, holds: 3, b: fresh(100_000), size: "light", outcome: "kept"},
		{name: "at the heavy threshold, an engine that holds requests", tokens: 100_000, holds: 3, b: fresh(100_000), size: "heavy", outcome: "would_move"},
		{name: "at the heavy threshold, requests that the router sent since the sample", tokens: 100_000, aInflight: 3, b: fresh(100_000), size: "heavy", outcome: "would_move"},
		{name: "at the heavy threshold, one request held", tokens: 100_000, holds: 1, b: fresh(100_000), size: "heavy", outcome: "kept"},
		{name: "an engine that reports none", tokens: 1000, pending: 50_000, b: sampled(requestCounts{hasWaiting: true, hasRunning: true}, 0), size: "light", outcome: "unreported"},
		{name: "a replica that was not sampled", tokens: 1000, pending: 50_000, b: func(*Enclave) {}, size: "light", outcome: "stale"},
		{name: "a sample of two seconds ago", tokens: 1000, pending: 50_000, b: sampled(requestCounts{hasPending: true}, 2*time.Second), size: "light", outcome: "would_move"},
		{name: "a sample of four seconds ago", tokens: 1000, pending: 50_000, b: sampled(requestCounts{hasPending: true}, 4*time.Second), size: "light", outcome: "stale"},
		{name: "b over the load cap", tokens: 1000, pending: 50_000, bInflight: observedLoadCap + 1, b: fresh(0), route: capped, size: "light", outcome: "kept"},
		{name: "b at the load cap", tokens: 1000, pending: 50_000, bInflight: observedLoadCap, b: fresh(0), route: capped, size: "light", outcome: "would_move"},
		{name: "b with more requests and no load cap", tokens: 1000, pending: 50_000, bInflight: observedLoadCap + 1, b: fresh(0), size: "light", outcome: "would_move"},
	} {
		m := newTestModel("a", "b")
		a, b := m.Enclaves["a"], m.Enclaves["b"]
		m.CacheRoute = tc.route
		reports(a, tc.pending, tc.holds)
		tc.b(b)
		a.inflight.Store(tc.aInflight)
		b.inflight.Store(tc.bInflight)
		before := placements(tc.size, tc.outcome)
		work := em.PromptWork(workTestModel, unkeyed(tc.tokens), nil, workObserveSettings)
		if got := placed(t, m, work, "a", "b"); got != "a" {
			t.Errorf("%s: sent to %s, not to a, which selection chose", tc.name, got)
		}
		work.Forwarded()
		work.Done()
		if got := placements(tc.size, tc.outcome) - before; got != 1 {
			t.Errorf("%s: counted %v times as %s and %s", tc.name, got, tc.size, tc.outcome)
		}
	}
}

func TestOnlyTheTierAndPoolSelectedForARequestAreWeighed(t *testing.T) {
	em, m := newWorkManager(), newTieredTestModel()
	counted := func(name string, pending map[string]float64, outcome string) {
		t.Helper()
		for host, enclave := range m.Enclaves {
			reports(enclave, pending[host], 0)
		}
		primary, spill, policy := m.ReservationPools(Caller{OrgID: reservationOverloadOrg})
		before := placements("light", outcome)
		work := em.PromptWork(workTestModel, unkeyed(1000), nil, workObserveSettings)
		enclave, _, _, _, _ := m.SelectServingByWork(work, []string{"warm", "sibling", "shared"}, true, primary, spill, policy)
		if enclave == nil {
			t.Fatalf("%s: no replica selected", name)
		}
		if enclave.host != "warm" {
			t.Errorf("%s: a reserved caller is sent to %s, not to warm, which selection chose", name, enclave.host)
		}
		enclave.ReleaseDispatch()
		work.Forwarded()
		work.Done()
		if got := placements("light", outcome) - before; got != 1 {
			t.Errorf("%s: counted %v times as %s", name, got, outcome)
		}
	}
	// The shared replica has no work at all, and is not of the pool that
	// selection chose for a reserved caller while that has room.
	counted("less work in the shared pool alone", map[string]float64{"warm": 60_000, "sibling": 60_000}, "kept")
	counted("less work on the other reserved replica", map[string]float64{"warm": 60_000, "sibling": 20_000}, "would_move")
	// A reserved replica at its running limit leaves the first tier, and
	// its work is no longer weighed.
	observeCounts(m.Enclaves["sibling"].metrics, 0, runningRequestLimit)
	counted("less work in another tier alone", map[string]float64{"warm": 60_000, "sibling": 20_000}, "kept")
}

func TestAnObservedRequestIsCountedAndRememberedWhereItWasSent(t *testing.T) {
	k := newWorkKey(t, workObserveSettings, "a", "b")
	first := k.shadow.Decide(workTestModel, k.opening("q"), k.pool, k.settings).Spread()[0]
	other := "a"
	if first == "a" {
		other = "b"
	}
	onFirst, onOther := k.m.Enclaves[first], k.m.Enclaves[other]

	// A conversation of 84,032 bytes of text, 21,008 tokens, opens while its
	// key's replica has 500,000 tokens to compute. Prompt work places it on
	// the other replica, and it is sent to its key's.
	question := map[string]any{"role": "user", "content": strings.Repeat("c", 80_000)}
	opening := k.work(k.request(question))
	reports(onFirst, 500_000, 0)
	reports(onOther, 0, 0)
	wouldMove := placements("light", "would_move")
	if got := placed(t, k.m, opening, first, other); got != first {
		t.Fatalf("a conversation was sent to %s, not to its key's %s", got, first)
	}
	if pendingOn(t, onFirst) != 521_008 || pendingOn(t, onOther) != 0 {
		t.Errorf("pending: %v on the replica that has the request and %v on the other, want 521008 and 0", pendingOn(t, onFirst), pendingOn(t, onOther))
	}
	opening.Forwarded()
	if got := placements("light", "would_move") - wouldMove; got != 1 {
		t.Errorf("counted %v times as a request that would move", got)
	}
	// Its response tells the shared prefix of its key: 95 of 100 tokens
	// were cached on the key's replica, 19,957.6 of the router's estimate.
	opening.learn(cachedUsage(2000, 1900))
	opening.Done()
	if pendingOn(t, onFirst) != 500_000 {
		t.Errorf("%v pending on its replica after the request ended, want 500000", pendingOn(t, onFirst))
	}
	prefix := func() float64 { return k.work(k.opening("u")).prefix }
	if got := prefix(); math.Abs(got-19_957.6) > 1e-6 {
		t.Fatalf("the prefix is %v after a response of the key's replica, want 19957.6", got)
	}

	// Its next turn has 308 tokens more, to compute where the conversation
	// was sent. The replica that prompt work placed it on holds nothing of
	// it.
	next := k.work(k.request(question,
		map[string]any{"role": "assistant", "content": strings.Repeat("a", 400)},
		map[string]any{"role": "user", "content": strings.Repeat("r", 800)}))
	if next.own(first) != 308 || next.own(other) != 21_316 {
		t.Errorf("the next turn has %v on the replica that served the conversation and %v on the other to compute, want 308 and 21316", next.own(first), next.own(other))
	}

	// A first turn that selection sends to a replica outside its key's
	// spread tells nothing of the shared prefix, although prompt work places
	// it on the key's replica.
	wouldMove = placements("light", "would_move")
	if got := k.serve(k.work(k.opening("s")), map[string]float64{other: 500_000}, []string{other, first}, cachedUsage(2000, 0)); got != other {
		t.Fatalf("a first turn was sent to %s, not to %s, the first of its order", got, other)
	}
	if got := placements("light", "would_move") - wouldMove; got != 1 {
		t.Errorf("counted %v times as a request that would move", got)
	}
	if got := prefix(); math.Abs(got-19_957.6) > 1e-6 {
		t.Errorf("the prefix is %v after a response from outside the key's spread, want 19957.6", got)
	}
}

func TestAnObservedRequestCountsOnItsReplicaUntilTheReplicaIsTakenToReportIt(t *testing.T) {
	em, m := newWorkManager(), newTestModel("a", "b")
	a, b := m.Enclaves["a"], m.Enclaves["b"]
	reports(a, 20_000, 0)
	reports(b, 0, 0)
	request := func() *PromptWork { return em.PromptWork(workTestModel, unkeyed(15_000), nil, workObserveSettings) }
	// Prompt work places both requests on b, 20,000 and then 35,000 lower,
	// and both are sent to a.
	before := time.Now()
	first, second := request(), request()
	if onFirst, onSecond := placed(t, m, first, "a", "b"), placed(t, m, second, "a", "b"); onFirst != "a" || onSecond != "a" {
		t.Fatalf("two requests sent to %s and %s, want a for both", onFirst, onSecond)
	}
	after := time.Now()
	if pendingOn(t, a) != 50_000 || pendingOn(t, b) != 0 {
		t.Fatalf("pending: %v on a, %v on b, want 50000 and 0", pendingOn(t, a), pendingOn(t, b))
	}

	// A page that the router asks for just after it forwarded the requests
	// does not hold them: they count beside the page, up to the hold time
	// after they were forwarded.
	page := func(pending float64) requestCounts { return requestCounts{pending: pending, hasPending: true} }
	a.metrics.prompts.record(page(20_000), before.Add(300*time.Millisecond))
	if pending, _, _ := a.metrics.prompts.pending(before.Add(300 * time.Millisecond)); pending != 50_000 {
		t.Errorf("a page asked for 300 ms after the requests: %v pending on a, want 50000", pending)
	}
	first.Computed()
	if pending, _, _ := a.metrics.prompts.pending(before.Add(300 * time.Millisecond)); pending != 35_000 {
		t.Errorf("%v pending on a after one of its requests was computed, want 35000", pending)
	}
	// A page asked for the hold time after is taken to hold the other.
	a.metrics.prompts.record(page(31_000), after.Add(promptChargeHold))
	if pending, _, _ := a.metrics.prompts.pending(after.Add(promptChargeHold)); pending != 31_000 {
		t.Errorf("a page asked for the hold time after the requests: %v pending on a, want 31000", pending)
	}
	second.Done()
}

func TestARequestThatPromptWorkDidNotPlaceIsNotCounted(t *testing.T) {
	em, m := newWorkManager(), newTestModel("a", "b")
	for _, enclave := range m.Enclaves {
		reports(enclave, 0, 0)
		tripBreaker(enclave)
	}
	// With every breaker open a replica takes the request as the last
	// resort, whatever its prompt work: the request counts as prompt work of
	// that replica, and as no placement.
	before := observedPlacements("kept") + observedPlacements("would_move") + observedPlacements("stale") + observedPlacements("unreported")
	work := em.PromptWork(workTestModel, unkeyed(1000), nil, workObserveSettings)
	host := placed(t, m, work, "a", "b")
	work.Forwarded()
	if got := pendingOn(t, m.Enclaves[host]); got != 1000 {
		t.Errorf("%v tokens count on the replica that has the request, want 1000", got)
	}
	work.Done()
	if got := observedPlacements("kept") + observedPlacements("would_move") + observedPlacements("stale") + observedPlacements("unreported") - before; got != 0 {
		t.Errorf("a request that was not placed was counted %v times", got)
	}
}

// routed sends req as the router does: the cache route decides with the
// load of the model's replicas, selection and prompt work choose the
// replica, and the cache route takes the landing. It returns the replica.
func (k *workKey) routed(req *cacheroute.Request, pending map[string]float64) string {
	k.t.Helper()
	for host, enclave := range k.m.Enclaves {
		reports(enclave, pending[host], 0)
	}
	d := k.shadow.Decide(workTestModel, req, k.m.CacheRoutePool(), k.settings)
	if d == nil {
		k.t.Fatal("no cache-route decision")
	}
	work := k.em.PromptWork(workTestModel, req, d, k.settings)
	host := placed(k.t, k.m, work, d.Order...)
	k.shadow.ObserveLanding(workTestModel, req, d, host, k.settings)
	work.Forwarded()
	work.Done()
	return host
}

// newStayedConversation opens a conversation of 21,008 tokens on a model
// whose keys stay after a move and whose place_by_prompt_work is placement.
// The load cap moves its key off home, the replica that the key ranks first,
// while home holds requests: the conversation is served on stayed, where the
// key then stays. later is the conversation's request after so many more
// exchanges, each of 308 or 309 tokens.
func newStayedConversation(t *testing.T, placement string) (k *workKey, home, stayed string, later func(exchanges int) *cacheroute.Request) {
	t.Helper()
	loadCap := observedLoadCap
	route := &config.CacheRouteConfig{Mode: "enforced", MinPromptBytes: 1, SplitThresholdRPM: 1000, MaxInflightDelta: &loadCap, StayAfterMove: true, PlaceByPromptWork: placement}
	k = newWorkKey(t, cacheroute.SettingsFrom(route), "a", "b")
	k.m.CacheRoute = route
	home, stayed = k.shadow.Decide(workTestModel, k.opening("q"), k.m.CacheRoutePool(), k.settings).Spread()[0], "a"
	if home == "a" {
		stayed = "b"
	}
	later = func(exchanges int) *cacheroute.Request {
		messages := []any{map[string]any{"role": "user", "content": strings.Repeat("c", 80_000)}}
		for range exchanges {
			messages = append(messages,
				map[string]any{"role": "assistant", "content": strings.Repeat("a", 400)},
				map[string]any{"role": "user", "content": strings.Repeat("r", 800)})
		}
		return k.request(messages...)
	}
	k.m.Enclaves[home].inflight.Store(observedLoadCap + 1)
	if got := k.routed(later(0), nil); got != stayed {
		t.Fatalf("with its key's replica over the load cap a conversation opened on %s, not on %s", got, stayed)
	}
	k.m.Enclaves[home].inflight.Store(0)
	return k, home, stayed, later
}

func TestAnObservedConversationIsWeighedFromTheReplicaItsKeyStaysOn(t *testing.T) {
	k, home, stayed, later := newStayedConversation(t, "observe")
	kept, wouldMove := observedPlacements("kept"), observedPlacements("would_move")
	if next := k.work(later(1)); next.own(stayed) != 308 || next.own(home) != 21_316 {
		t.Fatalf("the next turn has %v on the replica that its key stays on and %v on its key's home to compute, want 308 and 21316", next.own(stayed), next.own(home))
	}
	// With 15,000 tokens pending where its key stays, prompt work places the
	// turn there: its key's home has all of its prompt to compute. A turn
	// that the router has no record of is taken to be where its key stays.
	for _, lost := range []bool{false, true} {
		if lost {
			k.em.prompts = newPromptMemory(promptsKept)
		}
		if got := k.routed(later(1), map[string]float64{stayed: 15_000}); got != stayed {
			t.Errorf("record lost %t: a turn was sent to %s, not to %s, where its key stays", lost, got, stayed)
		}
	}
	if kept, wouldMove = observedPlacements("kept")-kept, observedPlacements("would_move")-wouldMove; kept != 2 || wouldMove != 0 {
		t.Errorf("two turns placed where their key stays: %v counted as kept and %v as ones that would move", kept, wouldMove)
	}
	// With 500,000 tokens pending there prompt work places the next turn on
	// its key's home, and the turn is sent where its key stays.
	wouldMove = observedPlacements("would_move")
	if got := k.routed(later(2), map[string]float64{stayed: 500_000}); got != stayed {
		t.Errorf("a turn was sent to %s, not to %s, where its key stays", got, stayed)
	}
	if got := observedPlacements("would_move") - wouldMove; got != 1 {
		t.Errorf("a turn that prompt work places on its key's home was counted %v times as one that would move", got)
	}
}
