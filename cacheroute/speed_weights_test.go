package cacheroute

import (
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/tinfoilsh/confidential-model-router/config"
)

// The speeds of the test pools, in prompt tokens a second: a replica twice
// as fast as the others.
const (
	slowSpeed = 6000.0
	fastSpeed = 12000.0
)

// The first-rank shares of a pool of one fast and two slow replicas under
// the speed weights, and how far a counted share may lie from them.
const (
	fastShare      = fastSpeed / (fastSpeed + 2*slowSpeed)
	equalShare     = 1.0 / 3
	shareTolerance = 0.04
)

// withSpeeds is a pool of unloaded replicas with the given speeds, zero for
// a replica whose speed is unknown.
func withSpeeds(pairs ...any) []Candidate {
	c := make([]Candidate, 0, len(pairs)/2)
	for i := 0; i < len(pairs); i += 2 {
		c = append(c, Candidate{Host: pairs[i].(string), Speed: pairs[i+1].(float64)})
	}
	return c
}

func fastAndTwoSlow() []Candidate {
	return withSpeeds("a", fastSpeed, "b", slowSpeed, "c", slowSpeed)
}

func near(got, want float64) bool {
	return got > want-shareTolerance && got < want+shareTolerance
}

func TestSpeedWeights(t *testing.T) {
	for _, pool := range [][]Candidate{
		hosts("a", "b", "c"),
		withSpeeds("a", slowSpeed, "b", slowSpeed, "c", 0.0),
	} {
		if w := speedWeights(pool); w != nil {
			t.Fatalf("a pool whose known speeds are equal must have no weights, got %v", w)
		}
	}

	pool := withSpeeds("a", fastSpeed, "b", slowSpeed, "c", slowSpeed, "d", 0.0)
	w := speedWeights(pool)
	for host, weight := range map[string]float64{"a": fastSpeed, "b": slowSpeed, "c": slowSpeed} {
		if w[host] != weight {
			t.Fatalf("weight of %s = %v, want its own speed %v: %v", host, w[host], weight, w)
		}
	}
	if w["d"] != typicalSpeed(pool) || w["d"] <= slowSpeed || w["d"] >= fastSpeed {
		t.Fatalf("a replica without a speed weighs %v, want the pool's typical %v, between the slow and the fast: %v", w["d"], typicalSpeed(pool), w)
	}

	pool = withSpeeds("a", slowSpeed*100, "b", slowSpeed/100, "c", slowSpeed, "d", slowSpeed, "e", slowSpeed)
	w, typical := speedWeights(pool), typicalSpeed(pool)
	if w["a"] != typical*maxRelativeSpeed || w["b"] != typical*minRelativeSpeed {
		t.Fatalf("weights must stay within the bounds around the typical speed %v: %v", typical, w)
	}
}

// TestSpeedWeightsOfKnownReplicasIgnoreTheOthers pins which weights follow
// the pool: one replica's new speed moves the typical speed, and with it the
// weight of a replica with no speed of its own, but no other known replica's.
func TestSpeedWeightsOfKnownReplicasIgnoreTheOthers(t *testing.T) {
	pool := func(d float64) []Candidate {
		return withSpeeds("a", fastSpeed, "b", slowSpeed, "c", slowSpeed*0.9, "d", d, "e", 0.0)
	}
	before, after := speedWeights(pool(slowSpeed*0.8)), speedWeights(pool(fastSpeed))
	if before["e"] == after["e"] {
		t.Fatalf("the typical speed did not move (%v then %v): the test pins nothing", before["e"], after["e"])
	}
	for _, host := range []string{"a", "b", "c"} {
		if before[host] != after[host] {
			t.Fatalf("weight of %s went from %v to %v when only d's speed changed", host, before[host], after[host])
		}
	}
}

// bimodalStep is the most the typical speed may move when one of 29
// replicas leaves a pool of two kinds of GPU in nearly equal numbers. The
// kinds differ by a factor of two, which is what a median would move by.
const bimodalStep = 0.05

// TestTypicalSpeedHoldsInAPoolOfTwoKinds is the pool the weights are for:
// one replica that restarts must not change what a replica without a speed
// weighs, nor the bounds, by the distance between the two kinds.
func TestTypicalSpeedHoldsInAPoolOfTwoKinds(t *testing.T) {
	pool := make([]Candidate, 0, 29)
	for i := range 15 {
		pool = append(pool, Candidate{Host: fmt.Sprintf("slow-%d", i), Speed: slowSpeed})
	}
	for i := range 14 {
		pool = append(pool, Candidate{Host: fmt.Sprintf("fast-%d", i), Speed: fastSpeed})
	}
	before := typicalSpeed(pool)
	pool[0].Speed = 0
	after := typicalSpeed(pool)
	if step := math.Abs(after-before) / before; step == 0 || step > bimodalStep {
		t.Fatalf("typical speed went from %v to %v (%.3f of it) when one slow replica lost its speed, want a step within %v", before, after, step, bimodalStep)
	}
	if w := speedWeights(pool); w["slow-1"] != slowSpeed || w["fast-0"] != fastSpeed {
		t.Fatalf("both kinds must keep their own speed as weight, inside the bounds: slow %v, fast %v", w["slow-1"], w["fast-0"])
	}
}

// TestRestsOnTheSetForASpreadConversation matches restsOn to pick, which
// places a busy conversation key by its set and not by the key's own order.
func TestRestsOnTheSetForASpreadConversation(t *testing.T) {
	pool := hosts("a", "b", "c", "d")
	for i := range 50 {
		conversation := testKey(i + 1000)
		req := &Request{Outcome: OutcomeKeyed, Key: testKey(i), conversation: &conversation}
		setFirst := rank(req.Key, pool)[0].Host
		byConversation := rank(conversation, rank(req.Key, pool)[:3])[0].Host
		if byConversation == setFirst {
			continue
		}
		if got := req.restsOn(pool, 3, nil); got != byConversation {
			t.Fatalf("a conversation rests on %s, want the first of its own order in the set, %s", got, byConversation)
		}
		req.hot = true
		if got := req.restsOn(pool, 3, nil); got != setFirst {
			t.Fatalf("a spread conversation rests on %s, want the set's first replica, %s", got, setFirst)
		}
		return
	}
	t.Fatal("no key whose conversation order differs from its set's")
}

func TestRankByGivesKeysInProportionToSpeed(t *testing.T) {
	pool := fastAndTwoSlow()
	weights := speedWeights(pool)
	const keys = 4000
	first := map[string]int{}
	for i := range keys {
		first[rankBy(testKey(i), pool, weights)[0].Host]++
	}
	if got := float64(first["a"]) / keys; !near(got, fastShare) {
		t.Fatalf("the replica twice as fast ranks first for %.3f of the keys, want about %.3f: %v", got, fastShare, first)
	}
	for _, host := range []string{"b", "c"} {
		if got := float64(first[host]) / keys; !near(got, (1-fastShare)/2) {
			t.Fatalf("%s ranks first for %.3f of the keys, want about %.3f: %v", host, got, (1-fastShare)/2, first)
		}
	}
}

// TestWeightedScoreAtTheEndsOfTheHashRange guards the fraction the score
// takes a logarithm of: at 0 or 1 the score would be zero or infinite.
func TestWeightedScoreAtTheEndsOfTheHashRange(t *testing.T) {
	lowest, highest := weightedScore(0, slowSpeed), weightedScore(math.MaxUint64, slowSpeed)
	if lowest <= 0 || math.IsInf(highest, 0) || math.IsNaN(highest) || highest <= lowest {
		t.Fatalf("scores of the lowest and the highest hash = %v and %v, want two finite positive scores in that order", lowest, highest)
	}
}

// TestRankByEqualWeightsKeepsTheUnweightedOrder ties the weighted score to
// the unweighted one: with it, weights that turn unequal move keys only
// because of the weights, never because the score changed its form.
func TestRankByEqualWeightsKeepsTheUnweightedOrder(t *testing.T) {
	pool := hosts("h1", "h2", "h3", "h4", "h5")
	equal := map[string]float64{}
	for _, c := range pool {
		equal[c.Host] = slowSpeed
	}
	for i := range 500 {
		key := testKey(i)
		weighted := rankBy(key, pool, equal)
		for j, c := range rank(key, pool) {
			if weighted[j].Host != c.Host {
				t.Fatalf("key %d: equal weights rank %v, the unweighted order is %v", i, weighted, rank(key, pool))
			}
		}
	}
}

// TestAFasterReplicaOnlyGainsKeys is the property that keeps a weight change
// cheap: no key moves between two replicas whose weights did not change.
func TestAFasterReplicaOnlyGainsKeys(t *testing.T) {
	pool := withSpeeds("a", fastSpeed, "b", slowSpeed, "c", slowSpeed, "d", slowSpeed)
	weights := speedWeights(pool)
	moved := 0
	for i := range 2000 {
		key := testKey(i)
		before, after := rank(key, pool)[0].Host, rankBy(key, pool, weights)[0].Host
		if before == after {
			continue
		}
		moved++
		if after != "a" {
			t.Fatalf("key %d moved from %s to %s, but only a's weight differs", i, before, after)
		}
	}
	if moved == 0 {
		t.Fatal("a replica twice as fast must gain keys")
	}
}

func TestPickByConversationFollowsSpeedWeights(t *testing.T) {
	const conversations = 3000
	share := func(weights map[string]float64) float64 {
		onFast := 0
		for i := range conversations {
			key := testKey(i)
			req := &Request{Outcome: OutcomeKeyed, conversation: &key, weights: weights}
			if host, _ := req.pick(fastAndTwoSlow(), 3, conversationInflightCap); host == "a" {
				onFast++
			}
		}
		return float64(onFast) / conversations
	}
	if got := share(nil); !near(got, equalShare) {
		t.Fatalf("without weights the fast replica holds %.3f of the conversations, want about %.3f", got, equalShare)
	}
	if got := share(speedWeights(fastAndTwoSlow())); !near(got, fastShare) {
		t.Fatalf("with weights the fast replica holds %.3f of the conversations, want about %.3f", got, fastShare)
	}
}

// conversationInflightCap is a load cap that no unloaded pool reaches.
const conversationInflightCap = 2

// speedSettings is an enforced model with the given speed weights mode.
func speedSettings(mode Mode) Settings {
	return Settings{Mode: ModeEnforced, Retention: DefaultRetention, SplitThresholdRPM: DefaultSplitThresholdRPM, MaxInflightDelta: -1, SpeedWeights: mode}
}

func TestSpeedWeightsShadowMetersAndLeavesPlacement(t *testing.T) {
	s := NewShadow(prometheus.NewRegistry())
	defer s.Close()
	model := "speed-shadow-" + t.Name()
	pool := Pool{Size: 3, Candidates: fastAndTwoSlow()}
	same := counterDelta(t, SpeedHomesTotal, model, SpeedHomeSame)
	moved := counterDelta(t, SpeedHomesTotal, model, SpeedHomeMoved)

	const requests = 600
	for i := range requests {
		key := testKey(i)
		off := s.Decide(model, &Request{Outcome: OutcomeKeyed, Key: key}, pool, speedSettings(ModeOff))
		req := &Request{Outcome: OutcomeKeyed, Key: key}
		d := s.Decide(model, req, pool, speedSettings(ModeShadow))
		if !slices.Equal(d.Order, off.Order) {
			t.Fatalf("key %d: shadow mode ordered %v, without the weights the order is %v", i, d.Order, off.Order)
		}
		s.ObserveLanding(model, req, d, d.Order[0], speedSettings(ModeShadow))
	}
	if got := same() + moved(); got != requests {
		t.Fatalf("%v requests metered, want every one of the %d that landed", got, requests)
	}
	// The fast replica's share grows from a third to a half, and nothing
	// else moves.
	if got := moved() / requests; !near(got, fastShare-equalShare) {
		t.Fatalf("%.3f of the requests would move, want about %.3f", got, fastShare-equalShare)
	}
}

func TestSpeedWeightsEnforcedPlacesBySpeed(t *testing.T) {
	s := NewShadow(prometheus.NewRegistry())
	defer s.Close()
	model := "speed-enforced-" + t.Name()
	pool := Pool{Size: 3, Candidates: fastAndTwoSlow()}
	moved := counterDelta(t, SpeedHomesTotal, model, SpeedHomeMoved)

	const requests = 3000
	onFast := 0
	for i := range requests {
		req := &Request{Outcome: OutcomeKeyed, Key: testKey(i)}
		d := s.Decide(model, req, pool, speedSettings(ModeEnforced))
		if d.Order[0] == "a" {
			onFast++
		}
		s.ObserveLanding(model, req, d, d.Order[0], speedSettings(ModeEnforced))
	}
	if got := float64(onFast) / requests; !near(got, fastShare) {
		t.Fatalf("the replica twice as fast serves %.3f of the keys, want about %.3f", got, fastShare)
	}
	if got := moved() / requests; !near(got, fastShare-equalShare) {
		t.Fatalf("%.3f of the requests are metered as placed elsewhere, want about %.3f", got, fastShare-equalShare)
	}

	unknown := Pool{Size: 3, Candidates: hosts("a", "b", "c")}
	for i := range 200 {
		key := testKey(i)
		off := s.Decide(model, &Request{Outcome: OutcomeKeyed, Key: key}, unknown, speedSettings(ModeOff))
		on := s.Decide(model, &Request{Outcome: OutcomeKeyed, Key: key}, unknown, speedSettings(ModeEnforced))
		if fmt.Sprint(on.Order) != fmt.Sprint(off.Order) {
			t.Fatalf("key %d: a pool with no known speed ordered %v, want the unweighted %v", i, on.Order, off.Order)
		}
	}
}

func TestSettingsResolveSpeedWeights(t *testing.T) {
	if got := defaultSettings().SpeedWeights; got != ModeOff {
		t.Fatalf("an unconfigured model has speed weights %q, want off", got)
	}
	for raw, want := range map[string]Mode{"": ModeOff, "off": ModeOff, "shadow": ModeShadow, "enforced": ModeEnforced, "on": ModeOff} {
		cfg := &config.CacheRouteConfig{Mode: "enforced", SpeedWeights: raw}
		if got := SettingsFrom(cfg).SpeedWeights; got != want {
			t.Fatalf("speed_weights %q resolves to %q, want %q", raw, got, want)
		}
	}
}
