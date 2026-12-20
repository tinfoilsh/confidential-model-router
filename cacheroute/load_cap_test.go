package cacheroute

import (
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/tinfoilsh/confidential-model-router/config"
)

func loaded(pairs ...any) []Candidate {
	c := make([]Candidate, 0, len(pairs)/2)
	for i := 0; i < len(pairs); i += 2 {
		c = append(c, Candidate{Host: pairs[i].(string), InFlight: pairs[i+1].(int)})
	}
	return c
}

func TestCappedPickDisabledMatchesLeastLoaded(t *testing.T) {
	ranked := loaded("warm", 9, "b", 3, "c", 0)
	host, demoted := cappedPick(ranked, 1, -1)
	if host != "warm" || demoted {
		t.Fatalf("disabled cap must keep the warm pick: got %s demoted=%v", host, demoted)
	}
}

func TestCappedPickUniformLoadKeepsWarm(t *testing.T) {
	// A uniformly busy pool must keep its warm picks: the cap is relative
	// to the pool minimum, not an absolute idleness requirement.
	ranked := loaded("warm", 12, "b", 12, "c", 12)
	host, demoted := cappedPick(ranked, 1, 0)
	if host != "warm" || demoted {
		t.Fatalf("uniform load must keep warm pick even at delta 0: got %s demoted=%v", host, demoted)
	}
}

func TestCappedPickDemotesOutlier(t *testing.T) {
	ranked := loaded("warm", 9, "b", 5, "c", 2)
	host, demoted := cappedPick(ranked, 1, 4)
	if host != "c" || !demoted {
		t.Fatalf("outlier warm home must demote to least-loaded: got %s demoted=%v", host, demoted)
	}
	// One request shallower and the warm pick is inside the cap again.
	ranked[0].InFlight = 6
	host, demoted = cappedPick(ranked, 1, 4)
	if host != "warm" || demoted {
		t.Fatalf("within-cap warm home must win: got %s demoted=%v", host, demoted)
	}
}

func TestCappedPickPrefersWithinCapWarmCopy(t *testing.T) {
	// A split key with one deep and one shallow warm copy serves at the
	// shallow copy — a warm hit, not a demotion.
	ranked := loaded("deep", 9, "shallow", 3, "cold", 1)
	host, demoted := cappedPick(ranked, 2, 4)
	if host != "shallow" || demoted {
		t.Fatalf("expected within-cap warm copy, got %s demoted=%v", host, demoted)
	}
}

func TestCappedPickTieFavorsWarmer(t *testing.T) {
	// Ties inside the warm set go to the higher-ranked (warmer) copy,
	// matching leastLoaded's behavior.
	ranked := loaded("warmest", 2, "second", 2, "cold", 0)
	host, demoted := cappedPick(ranked, 2, 4)
	if host != "warmest" || demoted {
		t.Fatalf("tie must favor the warmer copy: got %s demoted=%v", host, demoted)
	}
}

func TestDecideOrderSinksOverCapHosts(t *testing.T) {
	s := NewShadow(prometheus.NewRegistry())
	defer s.Close()

	pool := Pool{Size: 4, Candidates: loaded("a", 0, "b", 9, "c", 1, "d", 8)}
	cfg := Settings{Mode: ModeEnforced, Retention: DefaultRetention, SplitThresholdRPM: DefaultSplitThresholdRPM, MaxInflightDelta: 4}
	req := &Request{Outcome: OutcomeKeyed, Key: testKey(7), PromptBytes: 1024}

	d := s.Decide("m", req, pool, cfg)
	if d == nil {
		t.Fatal("expected a decision")
	}
	if len(d.Order) != 4 {
		t.Fatalf("order must contain every candidate once: %v", d.Order)
	}
	// b (9) and d (8) are over min(0)+4: they must trail a and c regardless
	// of their warmth rank.
	overCap := map[string]bool{"b": true, "d": true}
	if overCap[d.Order[0]] || overCap[d.Order[1]] {
		t.Fatalf("over-cap host ranked before within-cap hosts: %v", d.Order)
	}
	if !overCap[d.Order[2]] || !overCap[d.Order[3]] {
		t.Fatalf("over-cap hosts must sink to the tail: %v", d.Order)
	}
	if slices.Contains(d.Order[1:], d.Order[0]) {
		t.Fatalf("pick duplicated in order: %v", d.Order)
	}
}

func TestDecideDisabledCapKeepsFullRanking(t *testing.T) {
	s := NewShadow(prometheus.NewRegistry())
	defer s.Close()

	pool := Pool{Size: 3, Candidates: loaded("a", 0, "b", 9, "c", 1)}
	cfg := Settings{Mode: ModeEnforced, Retention: DefaultRetention, SplitThresholdRPM: DefaultSplitThresholdRPM, MaxInflightDelta: -1}
	req := &Request{Outcome: OutcomeKeyed, Key: testKey(7), PromptBytes: 1024}

	d := s.Decide("m", req, pool, cfg)
	if d == nil || len(d.Order) != 3 {
		t.Fatalf("expected full order, got %+v", d)
	}
}

// TestLoadDemotionCountedAtLandingNotDecision pins where the demotion is
// metered: a decision alone must not move the counter — the request it
// routes can still be rejected before dispatch — only the landing may.
func TestLoadDemotionCountedAtLandingNotDecision(t *testing.T) {
	s := NewShadow(prometheus.NewRegistry())
	defer s.Close()

	model := "demote-" + t.Name()
	key := testKey(42)
	candidates := hosts("a", "b", "c")
	// Make the key's whole warm set (r=1: its home) the load outlier.
	home := rank(key, candidates)[0].Host
	for i := range candidates {
		if candidates[i].Host == home {
			candidates[i].InFlight = 9
		}
	}
	pool := Pool{Size: 3, Candidates: candidates}
	cfg := Settings{Mode: ModeEnforced, Retention: DefaultRetention, SplitThresholdRPM: DefaultSplitThresholdRPM, MaxInflightDelta: 4}
	req := &Request{Outcome: OutcomeKeyed, Key: key, PromptBytes: 512}

	counter := LoadDemotionsTotal.WithLabelValues(model)
	before := testutil.ToFloat64(counter)

	d := s.Decide(model, req, pool, cfg)
	if d == nil {
		t.Fatal("expected a decision")
	}
	if d.Order[0] == home {
		t.Fatalf("outlier home must not be the pick: %v", d.Order)
	}
	if got := testutil.ToFloat64(counter); got != before {
		t.Fatalf("demotion counted at decision time: %v -> %v", before, got)
	}

	s.ObserveLanding(model, req, d, d.Order[0], cfg)
	if got := testutil.ToFloat64(counter); got != before+1 {
		t.Fatalf("demotion not counted at landing: %v -> %v", before, got)
	}
}

// loadedBy is the pool of replicas a, b and c with the in-flight counts load
// names, zero for the others.
func loadedBy(load map[string]int) Pool {
	return Pool{Size: 3, Candidates: loaded("a", load["a"], "b", load["b"], "c", load["c"])}
}

func TestKeyStaysWhereTheLoadCapMovedIt(t *testing.T) {
	s, clock, _ := newTestShadow(t)
	model := "stay-" + t.Name()
	cfg := Settings{Mode: ModeEnforced, Retention: DefaultRetention, SplitThresholdRPM: DefaultSplitThresholdRPM, MaxInflightDelta: 4, StayAfterMove: true}
	req := &Request{Outcome: OutcomeKeyed, Key: testKey(42), PromptBytes: 512}
	ranking := rankedHosts(req.Key, loadedBy(nil).Candidates)
	home, second, third := ranking[0], ranking[1], ranking[2]
	decide := func(load map[string]int) *Decision {
		t.Helper()
		d := s.Decide(model, req, loadedBy(load), cfg)
		if d == nil {
			t.Fatal("expected a decision")
		}
		return d
	}
	land := func(d *Decision) { s.ObserveLanding(model, req, d, d.Order[0], cfg) }

	moving := decide(map[string]int{home: 9, second: 1})
	if moving.Order[0] != third {
		t.Fatalf("the cap must move the key to the least-loaded replica %s: %v", third, moving.Order)
	}
	if d := decide(nil); d.Order[0] != home {
		t.Fatalf("a decision that did not land must move nothing: %v", d.Order)
	}
	land(moving)
	returning := cfg
	returning.StayAfterMove = false
	if d := s.Decide(model, req, loadedBy(nil), returning); d.Order[0] != home {
		t.Fatalf("a model whose keys do not stay must send the key home: %v", d.Order)
	}

	d := decide(nil)
	if !slices.Equal(d.Order, []string{third, home, second}) {
		t.Fatalf("the key must stay on %s with the rest of its ranking behind: %v", third, d.Order)
	}
	if d.home != home {
		t.Fatalf("a move must not change the key's home: got %s, want %s", d.home, home)
	}
	if d.demoted {
		t.Fatal("staying on the new replica is not a demotion")
	}
	land(d)

	clock.advance(cfg.Retention / 2)
	land(decide(nil))
	clock.advance(cfg.Retention * 3 / 4)
	if d := decide(nil); d.Order[0] != third {
		t.Fatalf("each request on the new replica must keep the key there for another retention window: %v", d.Order)
	}

	d = decide(map[string]int{third: 9})
	if d.Order[0] != home || !d.demoted {
		t.Fatalf("the new replica over the cap, the key must leave it for the next replica of its ranking: %v demoted=%v", d.Order, d.demoted)
	}
	land(d)
	land(decide(map[string]int{home: 9, third: 1}))
	if d := decide(nil); d.Order[0] != second {
		t.Fatalf("the latest move must be the one the key keeps: %v", d.Order)
	}

	clock.advance(cfg.Retention + time.Second)
	if d := decide(nil); d.Order[0] != home {
		t.Fatalf("past the retention window the new replica holds no cache and the key must go home: %v", d.Order)
	}
}

func TestShadowPickStaysWhereTheLoadCapMovedIt(t *testing.T) {
	s, _, _ := newTestShadow(t)
	model := "stay-" + t.Name()
	cfg := Settings{Mode: ModeShadow, Retention: DefaultRetention, SplitThresholdRPM: DefaultSplitThresholdRPM, MaxInflightDelta: 4, StayAfterMove: true}
	req := &Request{Outcome: OutcomeKeyed, Key: testKey(42), PromptBytes: 512}
	ranking := rankedHosts(req.Key, loadedBy(nil).Candidates)
	home, second, third := ranking[0], ranking[1], ranking[2]
	moved := counterDelta(t, PicksTotal, model, third, "1")
	atHome := counterDelta(t, PicksTotal, model, home, "1")

	// The random selector lands both requests on a replica the simulation
	// does not pick, so only the simulated move can carry over.
	s.Observe(model, req, loadedBy(map[string]int{home: 9, second: 1}), second, cfg)
	s.Observe(model, req, loadedBy(nil), second, cfg)
	if moved() != 2 || atHome() != 0 {
		t.Fatalf("the simulated pick must stay on %s: %v picks there, %v at home", third, moved(), atHome())
	}
}

func TestSettingsFromStayAfterMove(t *testing.T) {
	if SettingsFrom(nil).StayAfterMove || SettingsFrom(&config.CacheRouteConfig{Mode: "enforced"}).StayAfterMove {
		t.Fatal("keys must go back home unless the model says they stay")
	}
	oneKey := false
	if !SettingsFrom(&config.CacheRouteConfig{Mode: "enforced", KeyByConversation: &oneKey, StayAfterMove: true}).StayAfterMove {
		t.Fatal("stay_after_move must carry through")
	}
}

// conversationCap is the in-flight cap of a model that keys by conversation
// and names none.
const conversationCap = 2

func TestSettingsFromMaxInflightDelta(t *testing.T) {
	if got := SettingsFrom(nil).MaxInflightDelta; got != -1 {
		t.Fatalf("nil config must disable the cap, got %d", got)
	}
	oneKey := false
	if got := SettingsFrom(&config.CacheRouteConfig{Mode: "shadow", KeyByConversation: &oneKey}).MaxInflightDelta; got != -1 {
		t.Fatalf("omitted field must disable the cap for a model with one key, got %d", got)
	}
	if got := SettingsFrom(&config.CacheRouteConfig{Mode: "shadow"}).MaxInflightDelta; got != conversationCap {
		t.Fatalf("omitted field must give a model that keys by conversation the cap of %d, got %d", conversationCap, got)
	}
	zero := 0
	if got := SettingsFrom(&config.CacheRouteConfig{Mode: "shadow", MaxInflightDelta: &zero}).MaxInflightDelta; got != 0 {
		t.Fatalf("explicit 0 must be the strictest cap, got %d", got)
	}
	four := 4
	if got := SettingsFrom(&config.CacheRouteConfig{Mode: "shadow", MaxInflightDelta: &four}).MaxInflightDelta; got != 4 {
		t.Fatalf("explicit 4 must carry through, got %d", got)
	}
	negative := -3
	if got := SettingsFrom(&config.CacheRouteConfig{Mode: "shadow", MaxInflightDelta: &negative}).MaxInflightDelta; got != -1 {
		t.Fatalf("negative must disable the cap, got %d", got)
	}
}
