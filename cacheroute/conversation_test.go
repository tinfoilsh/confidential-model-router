package cacheroute

import (
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tinfoilsh/confidential-model-router/cachesalt"
	"github.com/tinfoilsh/confidential-model-router/config"
)

// byConversation is the settings of an enforced model that keys by
// conversation, with a load cap of four requests.
func byConversation() Settings {
	s := defaultSettings()
	s.Mode, s.MaxInflightDelta, s.KeyByConversation = ModeEnforced, 4, true
	return s
}

// harnessBody is a chat request of a harness whose tool definitions alone
// fill the prefix window, with the turns that follow its first user message.
func harnessBody(system, firstUser string, turns ...string) map[string]any {
	messages := []any{
		map[string]any{"role": "system", "content": system},
		map[string]any{"role": "user", "content": firstUser},
	}
	for _, turn := range turns {
		messages = append(messages,
			map[string]any{"role": "assistant", "content": "answer"},
			map[string]any{"role": "user", "content": turn},
		)
	}
	tool := map[string]any{"type": "function", "function": map[string]any{"name": "f", "description": strings.Repeat("d", 5000)}}
	return map[string]any{"tools": []any{tool}, "messages": messages}
}

// conversationKeys extracts the key of a body and its conversation key, the
// zero key when it has none.
func conversationKeys(t *testing.T, body map[string]any, path string) (key, conversation Key) {
	t.Helper()
	req := ExtractRequest(body, path, testSalt, byConversation())
	if req.Outcome != OutcomeKeyed {
		t.Fatalf("fixture not keyed: %s", req.Outcome)
	}
	if req.conversation == nil {
		return req.Key, Key{}
	}
	return req.Key, *req.conversation
}

func TestKeyByConversationDerivesASetKeyAndAConversationKey(t *testing.T) {
	const chat = "/v1/chat/completions"
	set, first := conversationKeys(t, harnessBody("sys", "first conversation"), chat)

	otherSet, second := conversationKeys(t, harnessBody("sys", "second conversation"), chat)
	if otherSet != set {
		t.Error("the conversations of one harness must share their set key")
	}
	if second == first {
		t.Error("each conversation must have its own conversation key")
	}
	if otherSet, _ := conversationKeys(t, harnessBody("other sys", "first conversation"), chat); otherSet == set {
		t.Error("the system prompt must move the set key however large the tools are")
	}
	if laterSet, later := conversationKeys(t, harnessBody("sys", "first conversation", "follow-up"), chat); laterSet != set || later != first {
		t.Error("a later turn must keep both keys of its conversation")
	}

	namedSet, named := conversationKeys(t, withCacheKey(harnessBody("sys", "first conversation"), "k"), chat)
	if namedSet != set {
		t.Error("prompt_cache_key must not move the set key")
	}
	if named == first {
		t.Error("prompt_cache_key must feed the conversation key")
	}
	if _, again := conversationKeys(t, withCacheKey(harnessBody("sys", "first conversation", "follow-up"), "k"), chat); again != named {
		t.Error("one prompt_cache_key and one first user message must give one conversation key")
	}
	if _, other := conversationKeys(t, withCacheKey(harnessBody("sys", "second conversation"), "k"), chat); other == named {
		t.Error("two first user messages under one prompt_cache_key must give two conversation keys")
	}
	noUser := withCacheKey(harnessBody("sys", ""), "k")
	noUser["messages"] = noUser["messages"].([]any)[:1]
	if _, alone := conversationKeys(t, noUser, chat); alone == (Key{}) || alone == named {
		t.Error("a prompt_cache_key without a user message must still name a conversation, its own")
	}
}

// TestToolsThatFillTheirWindowMakeASet gives a caller tool definitions that
// fill their window as far as flattening can: it stops three bytes short,
// where no further length prefix fits.
func TestToolsThatFillTheirWindowMakeASet(t *testing.T) {
	tools := []any{map[string]any{"type": "function", "function": map[string]any{"name": "f", "description": strings.Repeat("d", 990)}}}
	if n := len(flattenValue(tools, prefixWindowCap)); n != prefixWindowCap-3 {
		t.Fatalf("the fixture flattens to %d bytes, want %d", n, prefixWindowCap-3)
	}
	body := map[string]any{"tools": tools, "messages": []any{map[string]any{"role": "user", "content": strings.Repeat("u", 5000)}}}
	if key, conversation := conversationKeys(t, body, "/v1/chat/completions"); conversation == (Key{}) || key == conversation {
		t.Fatal("tools that fill their window must make a set, with the conversation key inside it")
	}
}

// TestConversationKeyWindow pins what bounds the cost of the conversation
// key: the first user message counts up to the window, and beyond it by its
// length alone.
func TestConversationKeyWindow(t *testing.T) {
	key := func(firstUser string) Key {
		t.Helper()
		_, conversation := conversationKeys(t, harnessBody("sys", firstUser), "/v1/chat/completions")
		return conversation
	}
	shared := strings.Repeat("p", conversationWindowCap)
	if key("A"+shared) == key("B"+shared) {
		t.Error("a difference inside the window must change the conversation key")
	}
	if key(shared+"AAAA") != key(shared+"BBBB") {
		t.Error("a difference beyond the window, at the same length, must not change the conversation key")
	}
	if key(shared+"AAAA") == key(shared+"AAAAA") {
		t.Error("the length of the whole first user message must change the conversation key")
	}
}

func TestKeyByConversationWithoutAFirstMessage(t *testing.T) {
	long := strings.Repeat("x", 5000)

	set, conversation := conversationKeys(t, map[string]any{"prompt": long}, "/v1/completions")
	if conversation != (Key{}) {
		t.Error("a completions prompt names no conversation")
	}
	if otherSet, _ := conversationKeys(t, map[string]any{"prompt": "y" + long}, "/v1/completions"); otherSet == set {
		t.Error("the prefix of a completions prompt must move the set key")
	}

	response := func(input string, previous any) map[string]any {
		return map[string]any{
			"instructions":         long,
			"input":                []any{map[string]any{"role": "user", "content": input}},
			"previous_response_id": previous,
		}
	}
	set, conversation = conversationKeys(t, response("first turn", nil), "/v1/responses")
	if conversation == (Key{}) {
		t.Error("the first user message of a whole input must name the conversation")
	}
	for _, turn := range []string{"second turn", "third turn"} {
		if storedSet, stored := conversationKeys(t, response(turn, "resp_1"), "/v1/responses"); storedSet != set || stored != (Key{}) {
			t.Errorf("%s: an input that continues a stored response must be keyed by its set alone", turn)
		}
	}
}

// TestDeriveKeysPinned pins the construction of the keys against a
// hand-framed reference and against goldens from an independent
// implementation (Python hashlib): changing it re-homes every key of the
// models that key by conversation.
func TestDeriveKeysPinned(t *testing.T) {
	const secret = "test-routing-secret-0123456789abcdef"
	body := func(system string) map[string]any {
		return map[string]any{"messages": []any{
			map[string]any{"role": "system", "content": system},
			map[string]any{"role": "user", "content": "user prompt"},
		}}
	}
	settings := Settings{Mode: ModeShadow, MinPromptBytes: 1, Secret: secret, KeyByConversation: true}
	lp := func(s string) string {
		n := len(s)
		return string([]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}) + s
	}
	// A system prompt that fills its window is shared by a set; its window
	// holds a length and the bytes that fit after it.
	shared := strings.Repeat("s", 2*prefixWindowCap)
	systemOnly := withCacheKey(body(shared), "group-1")
	systemOnly["messages"] = systemOnly["messages"].([]any)[:1]
	set := Key(cachesalt.Sum(setKeyDomainTag, secret, testSalt, "", lp(shared[:prefixWindowCap-4])))
	short := Key(cachesalt.Sum(setKeyDomainTag, secret, testSalt, "", lp("sys prompt")))
	named := func(set Key, promptCacheKey, window, length string) Key {
		return Key(cachesalt.Sum(conversationKeyDomainTag, string(set[:]), promptCacheKey, window, length))
	}

	for _, tt := range []struct {
		name                          string
		body                          map[string]any
		wantKey, wantConversation     Key
		goldenKey, goldenConversation string
	}{
		{
			"first user message", body(shared), set, named(set, "", lp("user prompt"), "11"),
			"2ea5a9495fa7f33308f2eb96cd99bca0132f32cb6e87822a70309dfd780f3f67",
			"2f35b9f6b6aeb7b5f5ff39f9311b79504bef926bece221accfa79b560a023329",
		},
		{
			"prompt_cache_key and first user message", withCacheKey(body(shared), "group-1"), set, named(set, "group-1", lp("user prompt"), "11"),
			"2ea5a9495fa7f33308f2eb96cd99bca0132f32cb6e87822a70309dfd780f3f67",
			"a7132e916ee096006c7854b29cbb6cef09e11db7ad0be422561e001f838f6903",
		},
		{
			"prompt_cache_key alone", systemOnly, set, named(set, "group-1", "", ""),
			"2ea5a9495fa7f33308f2eb96cd99bca0132f32cb6e87822a70309dfd780f3f67",
			"b464da366a09b6c936cdb913ee66948b5cc2c731d5b2e0c4e1486283a6934179",
		},
		{
			"too little shared for a set", body("sys prompt"), named(short, "", lp("user prompt"), "11"), named(short, "", lp("user prompt"), "11"),
			"5c5fe815aa34a28b08af1620094839079b2f9bb76b67c855c5e437339b77517b",
			"5c5fe815aa34a28b08af1620094839079b2f9bb76b67c855c5e437339b77517b",
		},
	} {
		got := ExtractRequest(tt.body, "/v1/chat/completions", testSalt, settings)
		if got.Outcome != OutcomeKeyed || got.conversation == nil {
			t.Fatalf("%s: not keyed by conversation: %s", tt.name, got.Outcome)
		}
		if got.Key != tt.wantKey || *got.conversation != tt.wantConversation {
			t.Fatalf("%s: keys = %x, %x, want hand-framed %x, %x", tt.name, got.Key, *got.conversation, tt.wantKey, tt.wantConversation)
		}
		if key, conversation := hex.EncodeToString(got.Key[:]), hex.EncodeToString(got.conversation[:]); key != tt.goldenKey || conversation != tt.goldenConversation {
			t.Fatalf("%s: keys = %s, %s, want golden %s, %s", tt.name, key, conversation, tt.goldenKey, tt.goldenConversation)
		}
	}
}

// conversationOn returns a request whose conversation key ranks host first
// among set.
func conversationOn(t *testing.T, host string, set []Candidate) *Request {
	t.Helper()
	for i := range 100 {
		if key := testKey(i); rankedHosts(key, set)[0] == host {
			return &Request{Outcome: OutcomeKeyed, conversation: &key}
		}
	}
	t.Fatalf("no conversation key ranks %s first", host)
	return nil
}

func TestPickByConversation(t *testing.T) {
	req := conversationOn(t, "c", hosts("a", "b", "c"))
	inSet := rankedHosts(*req.conversation, hosts("a", "b", "c"))
	second := inSet[1]
	// The set is the first three replicas of the set key's order a to e.
	pick := func(delta int, load map[string]int) (string, bool) {
		return req.pick(loaded("a", load["a"], "b", load["b"], "c", load["c"], "d", load["d"], "e", load["e"]), len(inSet), delta)
	}

	if host, demoted := pick(4, map[string]int{"c": 4}); host != "c" || demoted {
		t.Fatalf("a conversation must take the first replica of its order within the cap, not the least loaded: got %s demoted=%v", host, demoted)
	}
	if host, demoted := pick(4, map[string]int{"c": 5, second: 3}); host != second || demoted {
		t.Fatalf("over the cap, the next replica of the conversation's order in the set must serve: got %s demoted=%v", host, demoted)
	}
	if host, demoted := pick(4, map[string]int{"a": 9, "b": 9, "c": 9, "d": 2}); host != "d" || !demoted {
		t.Fatalf("the whole set over the cap, the next replica of the set key's order within the cap must serve: got %s demoted=%v", host, demoted)
	}
	if host, demoted := pick(-1, map[string]int{"c": 50}); host != "c" || demoted {
		t.Fatalf("a disabled cap must keep the conversation on its first replica: got %s demoted=%v", host, demoted)
	}
}

// TestDecideByConversation runs real requests of one harness through an
// enforced decision and through the shadow simulation, with a set of two.
func TestDecideByConversation(t *testing.T) {
	s, _, _ := newTestShadow(t)
	model := "conversation-" + t.Name()
	cfg := byConversation()
	turn := func(conversation string, turns ...string) *Request {
		return ExtractRequest(harnessBody("sys", conversation, turns...), "/v1/chat/completions", testSalt, cfg)
	}
	pool := Pool{Size: 4, Candidates: hosts("a", "b", "c", "d")}
	setOrder := rankedHosts(turn("0").Key, pool.Candidates)

	if d := s.Decide(model, turn("0"), pool, cfg); d.Order[0] != setOrder[0] {
		t.Fatalf("a set of one must serve every conversation at its home %s: %v", setOrder[0], d.Order)
	}
	// One request a minute over the split threshold: a set of two.
	for range DefaultSplitThresholdRPM + 1 {
		s.ObserveLanding(model, turn("0"), s.Decide(model, turn("0"), pool, cfg), setOrder[0], cfg)
	}

	// The less loaded replica of the set would take every request of a
	// least-loaded pick.
	busy := Pool{Size: 4, Candidates: loaded(setOrder[0], 3, setOrder[1], 0, setOrder[2], 0, setOrder[3], 0)}
	served := map[string]int{}
	for _, conversation := range []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11", "12"} {
		d := s.Decide(model, turn(conversation), pool, cfg)
		if !slices.Contains(setOrder[:2], d.Order[0]) || !slices.Contains(setOrder[:2], d.Order[1]) || !slices.Equal(d.Order[2:], setOrder[2:]) {
			t.Fatalf("the order must be the set %v, then the rest of the set key's order %v: %v", setOrder[:2], setOrder[2:], d.Order)
		}
		if later := s.Decide(model, turn(conversation, "follow-up"), busy, cfg); later.Order[0] != d.Order[0] {
			t.Fatalf("a later turn must stay on its conversation's replica %s within the cap: %v", d.Order[0], later.Order)
		}
		simulated := counterDelta(t, PicksTotal, model, d.Order[0], "2")
		shadow := cfg
		shadow.Mode = ModeShadow
		s.Observe(model, turn(conversation, "follow-up"), busy, setOrder[3], shadow)
		if simulated() != 1 {
			t.Fatalf("the shadow simulation must pick the conversation's replica %s", d.Order[0])
		}
		served[d.Order[0]]++
	}
	if len(served) != 2 {
		t.Fatalf("the conversations must spread over both replicas of their set: %v", served)
	}
}

func TestKeyByConversationKeepsNoMove(t *testing.T) {
	s, _, _ := newTestShadow(t)
	model := "conversation-" + t.Name()
	four := 4
	cfg := SettingsFrom(&config.CacheRouteConfig{Mode: "enforced", StayAfterMove: true, MaxInflightDelta: &four})
	turn := func(conversation string, turns ...string) *Request {
		return ExtractRequest(harnessBody("sys", conversation, turns...), "/v1/chat/completions", testSalt, cfg)
	}
	setOrder := rankedHosts(turn("1").Key, hosts("a", "b", "c"))

	moving := s.Decide(model, turn("1"), loadedBy(map[string]int{setOrder[0]: 9, setOrder[2]: 1}), cfg)
	if moving.Order[0] != setOrder[1] || !moving.demoted {
		t.Fatalf("the cap must move the request to the next replica of the set key's order %s: %v demoted=%v", setOrder[1], moving.Order, moving.demoted)
	}
	s.ObserveLanding(model, turn("1"), moving, moving.Order[0], cfg)
	for _, conversation := range []string{"1", "2"} {
		if d := s.Decide(model, turn(conversation, "follow-up"), loadedBy(nil), cfg); d.Order[0] != setOrder[0] {
			t.Fatalf("a later turn of conversation %s must go where its keys point, %s, whatever the cap moved before: %v", conversation, setOrder[0], d.Order)
		}
	}
}

// TestRequestWithoutAConversationBalancesInItsSet sends completions, which
// name no conversation, to a set of two.
func TestRequestWithoutAConversationBalancesInItsSet(t *testing.T) {
	s, _, _ := newTestShadow(t)
	model := "conversation-" + t.Name()
	cfg := byConversation()
	req := ExtractRequest(map[string]any{"prompt": strings.Repeat("x", 5000)}, "/v1/completions", testSalt, cfg)
	pool := Pool{Size: 4, Candidates: hosts("a", "b", "c", "d")}
	setOrder := rankedHosts(req.Key, pool.Candidates)
	for range DefaultSplitThresholdRPM + 1 {
		s.ObserveLanding(model, req, s.Decide(model, req, pool, cfg), setOrder[0], cfg)
	}

	busy := Pool{Size: 4, Candidates: loaded(setOrder[0], 3, setOrder[1], 1, setOrder[2], 0, setOrder[3], 0)}
	if d := s.Decide(model, req, busy, cfg); d.Order[0] != setOrder[1] {
		t.Fatalf("a request that names no conversation must take the least loaded replica of its set, %s: %v", setOrder[1], d.Order)
	}
}

// TestNoSharedPrefixSpreadsConversationsOverThePool sends the conversations
// of a caller with no tools and a short system prompt.
func TestNoSharedPrefixSpreadsConversationsOverThePool(t *testing.T) {
	s, _, _ := newTestShadow(t)
	model := "conversation-" + t.Name()
	cfg := byConversation()
	pool := Pool{Size: 4, Candidates: hosts("a", "b", "c", "d")}
	homes := map[string]bool{}
	for _, conversation := range []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11", "12"} {
		first := strings.Repeat("u", 5000) + conversation
		req := ExtractRequest(chatBody("sys", first), "/v1/chat/completions", testSalt, cfg)
		if req.conversation == nil || req.Key != *req.conversation {
			t.Fatalf("with too little shared for a set, the conversation key must be the request's one key")
		}
		d := s.Decide(model, req, pool, cfg)
		later := chatBody("sys", first)
		later["messages"] = append(later["messages"].([]any), map[string]any{"role": "assistant", "content": "answer"})
		if again := s.Decide(model, ExtractRequest(later, "/v1/chat/completions", testSalt, cfg), pool, cfg); again.Order[0] != d.Order[0] {
			t.Fatalf("a later turn must stay on its conversation's replica %s: %v", d.Order[0], again.Order)
		}
		homes[d.Order[0]] = true
	}
	if len(homes) < 3 {
		t.Fatalf("twelve conversations with no shared prefix must spread over the pool of four, not stay in a set: %v", homes)
	}
}

// TestConversationKeyUnderLoad puts one conversation's replica deeper and
// deeper in flight, with a cap the model names and without one.
func TestConversationKeyUnderLoad(t *testing.T) {
	s, _, _ := newTestShadow(t)
	four, none := 4, -1
	for _, tt := range []struct {
		name         string
		cap          *int
		stays, moves int
	}{
		{"no cap named", nil, 2, 3},
		{"a cap of four", &four, 4, 5},
		{"cap disabled", &none, 50, -1},
	} {
		cfg := SettingsFrom(&config.CacheRouteConfig{Mode: "enforced", MaxInflightDelta: tt.cap})
		req := ExtractRequest(harnessBody("sys", "conversation"), "/v1/chat/completions", testSalt, cfg)
		home := s.Decide("load-"+t.Name(), req, loadedBy(nil), cfg).Order[0]
		if d := s.Decide("load-"+t.Name(), req, loadedBy(map[string]int{home: tt.stays}), cfg); d.Order[0] != home {
			t.Errorf("%s: %d requests deeper than the least loaded replica, the conversation must stay: %v", tt.name, tt.stays, d.Order)
		}
		if tt.moves < 0 {
			continue
		}
		if d := s.Decide("load-"+t.Name(), req, loadedBy(map[string]int{home: tt.moves}), cfg); d.Order[0] == home {
			t.Errorf("%s: %d requests deeper than the least loaded replica, the conversation must move: %v", tt.name, tt.moves, d.Order)
		}
	}
}

// TestSetHoldsItsSizeWhileItsRateDips moves a set's rate back and forth
// across the split threshold, then leaves it low.
func TestSetHoldsItsSizeWhileItsRateDips(t *testing.T) {
	// A minute's rate over the split threshold.
	const burst = DefaultSplitThresholdRPM + 1
	s, clock, _ := newTestShadow(t)
	model := "conversation-" + t.Name()
	cfg := byConversation()
	turn := func(conversation string) *Request {
		return ExtractRequest(harnessBody("sys", conversation), "/v1/chat/completions", testSalt, cfg)
	}
	pool := Pool{Size: 4, Candidates: hosts("a", "b", "c", "d")}
	land := func(requests int) {
		for range requests {
			s.ObserveLanding(model, turn("0"), s.Decide(model, turn("0"), pool, cfg), "a", cfg)
		}
	}
	// placement is the set's size and the replica of each of eight conversations.
	placement := func() string {
		out := ""
		for _, conversation := range []string{"1", "2", "3", "4", "5", "6", "7", "8"} {
			d := s.Decide(model, turn(conversation), pool, cfg)
			out += strconv.Itoa(d.r) + d.Order[0] + " "
		}
		return out
	}

	land(burst)
	grown := placement()
	if !strings.HasPrefix(grown, "2") {
		t.Fatalf("a rate over the split threshold must grow the set to two at once: %s", grown)
	}
	// One replica is left for a moment: the set is clipped to it, and holds
	// its size for the replicas' return.
	alone := Pool{Size: 4, Candidates: hosts("a")}
	if d := s.Decide(model, turn("1"), alone, cfg); d == nil || d.r != 1 {
		t.Fatalf("a set must not hold more replicas than the pool has left: %+v", d)
	} else {
		s.ObserveLanding(model, turn("1"), d, "a", cfg)
	}
	oneKey := defaultSettings()
	oneKey.Mode = ModeEnforced
	for range burst {
		s.ObserveLanding(model, keyedRequest(t, "one key", 100), s.Decide(model, keyedRequest(t, "one key", 100), pool, oneKey), "a", oneKey)
	}
	for range 3 {
		clock.advance(90 * time.Second)
		if d := s.Decide(model, keyedRequest(t, "one key", 100), pool, oneKey); d.r != 1 {
			t.Fatalf("a model with one key must shrink a key's set with its rate, at once: %d replicas", d.r)
		}
		if got := placement(); got != grown {
			t.Fatalf("a rate that dips under the threshold must keep the set and every conversation's replica: %s, want %s", got, grown)
		}
		land(burst)
		if got := placement(); got != grown {
			t.Fatalf("a rate back over the threshold must keep the set and every conversation's replica: %s, want %s", got, grown)
		}
	}
	for low := time.Minute; low < setShrinkHold; low += time.Minute {
		clock.advance(time.Minute)
		land(1)
	}
	if got := placement(); got != grown {
		t.Fatalf("the set must hold its size until its rate has been low for %s: %s, want %s", setShrinkHold, got, grown)
	}
	clock.advance(time.Minute)
	if got := placement(); !strings.HasPrefix(got, "1") {
		t.Fatalf("a rate low for %s must shrink the set to one: %s", setShrinkHold, got)
	}
}

// TestSetKeepsItsSizeThroughSilence stops the requests of a set of three for
// longer than its hold, then sends them at a low rate.
func TestSetKeepsItsSizeThroughSilence(t *testing.T) {
	s, clock, _ := newTestShadow(t)
	model := "conversation-" + t.Name()
	cfg := byConversation()
	turn := func(conversation string) *Request {
		return ExtractRequest(harnessBody("sys", conversation), "/v1/chat/completions", testSalt, cfg)
	}
	pool := Pool{Size: 4, Candidates: hosts("a", "b", "c", "d")}
	land := func(requests int) {
		for range requests {
			s.ObserveLanding(model, turn("0"), s.Decide(model, turn("0"), pool, cfg), "a", cfg)
		}
	}
	// placement is the set's size and the replica of each of eight conversations.
	placement := func() string {
		out := ""
		for _, conversation := range []string{"1", "2", "3", "4", "5", "6", "7", "8"} {
			d := s.Decide(model, turn(conversation), pool, cfg)
			out += strconv.Itoa(d.r) + d.Order[0] + " "
		}
		return out
	}

	land(2*DefaultSplitThresholdRPM + 1)
	grown := placement()
	if !strings.HasPrefix(grown, "3") {
		t.Fatalf("a rate over twice the split threshold must grow the set to three: %s", grown)
	}
	clock.advance(setShrinkHold + time.Minute)
	if got := placement(); got != grown {
		t.Fatalf("a hold without any request must keep the set and every conversation's replica: %s, want %s", got, grown)
	}
	for low := time.Minute; low < setShrinkHold; low += time.Minute {
		land(1)
		clock.advance(time.Minute)
	}
	if got := placement(); got != grown {
		t.Fatalf("the first request after the silence must start another hold of the same size: %s, want %s", got, grown)
	}
	land(1)
	clock.advance(time.Minute)
	if got := placement(); !strings.HasPrefix(got, "1") {
		t.Fatalf("requests at a low rate for the whole of that hold must shrink the set to one: %s", got)
	}
}

// TestSetShrinksToTheLargestSizeAskedFor lets a set of three run out of its
// hold while its rate asks for two replicas, then for one.
func TestSetShrinksToTheLargestSizeAskedFor(t *testing.T) {
	s, clock, _ := newTestShadow(t)
	model := "conversation-" + t.Name()
	cfg := byConversation()
	req := ExtractRequest(harnessBody("sys", "0"), "/v1/chat/completions", testSalt, cfg)
	pool := Pool{Size: 4, Candidates: hosts("a", "b", "c", "d")}
	land := func(requests int) {
		for range requests {
			s.ObserveLanding(model, req, s.Decide(model, req, pool, cfg), "a", cfg)
		}
	}
	check := func(want int, when string) {
		t.Helper()
		if got := s.Decide(model, req, pool, cfg).r; got != want {
			t.Fatalf("%s: a set of %d, want %d", when, got, want)
		}
	}

	land(2*DefaultSplitThresholdRPM + 1)
	check(3, "at a rate over twice the split threshold")
	clock.advance(2 * time.Minute)
	land(DefaultSplitThresholdRPM + 1)
	clock.advance(setShrinkHold - 3*time.Minute)
	land(1)
	check(3, "a minute before the end of the hold, the rate having asked for two then for one")
	clock.advance(time.Minute)
	check(2, "at the end of the hold, the largest size asked for during it")
	land(1)
	check(2, "after the next request")
	for held := time.Minute; held < setShrinkHold; held += time.Minute {
		clock.advance(time.Minute)
		land(1)
	}
	check(2, "a minute before the end of the next hold")
	clock.advance(time.Minute)
	check(1, "at the end of the next hold, the rate having asked for one alone")
}

func TestSettingsFromKeyByConversation(t *testing.T) {
	if SettingsFrom(nil).KeyByConversation {
		t.Fatal("a model without a cache_route block has no keys")
	}
	if !SettingsFrom(&config.CacheRouteConfig{Mode: "shadow"}).KeyByConversation {
		t.Fatal("a model must key by conversation unless it says otherwise")
	}
	oneKey := false
	if SettingsFrom(&config.CacheRouteConfig{Mode: "enforced", KeyByConversation: &oneKey}).KeyByConversation {
		t.Fatal("key_by_conversation: false must keep the one key")
	}
}

// pendingBy is the pool of replicas a, b and c, each with a fresh figure of
// the pending prompt tokens that tokens names, zero for the others.
func pendingBy(tokens map[string]int) Pool {
	pool := loadedBy(nil)
	for i, c := range pool.Candidates {
		pool.Candidates[i].PendingTokens, pool.Candidates[i].PendingKnown = tokens[c.Host], true
	}
	return pool
}

func TestPromptWorkCap(t *testing.T) {
	const margin = 1000
	s, _, _ := newTestShadow(t)
	model := "work-" + t.Name()
	cfg := byConversation()
	cfg.MaxPendingTokens = margin
	first := ExtractRequest(harnessBody("sys", "conversation"), "/v1/chat/completions", testSalt, cfg)
	later := ExtractRequest(harnessBody("sys", "conversation", "follow-up"), "/v1/chat/completions", testSalt, cfg)
	own := later.PromptTokens()
	order := s.Decide(model, first, pendingBy(nil), cfg).Order
	home, next, last := order[0], order[1], order[2]
	check := func(why string, req *Request, pool Pool, want string, demoted bool) {
		t.Helper()
		if d := s.Decide(model, req, pool, cfg); d.Order[0] != want || d.demoted != demoted {
			t.Fatalf("%s: order %v demoted=%v, want %s first and demoted=%v", why, d.Order, d.demoted, want, demoted)
		}
	}

	check("a first turn stays within the margin", first, pendingBy(map[string]int{home: margin}), home, false)
	check("a first turn leaves beyond the margin", first, pendingBy(map[string]int{home: margin + 1}), next, true)
	check("a later turn adds its own prompt to the margin", later, pendingBy(map[string]int{home: margin + own}), home, false)
	check("a later turn leaves when the wait exceeds its own prompt", later, pendingBy(map[string]int{home: margin + own + 1}), next, true)
	check("every replica over the bound, the least pending serves", first, pendingBy(map[string]int{home: 3000 * margin, next: 60 * margin, last: 500 * margin}), next, true)

	// at is the pool with home's requests in flight and whether its figure
	// is fresh. Nine requests in flight are over the in-flight cap of four.
	at := func(inFlight int, fresh bool, tokens map[string]int) Pool {
		pool := pendingBy(tokens)
		i := slices.IndexFunc(pool.Candidates, func(c Candidate) bool { return c.Host == home })
		pool.Candidates[i].InFlight, pool.Candidates[i].PendingKnown = inFlight, fresh
		return pool
	}
	check("pending prompt tokens within the bound do not lift the in-flight cap", first, at(9, true, nil), next, true)
	check("the least pending serves among the replicas within the in-flight cap", first, at(9, true, map[string]int{home: 2 * margin, next: 60 * margin, last: 500 * margin}), next, true)
	check("a replica without a fresh figure keeps the in-flight cap", first, at(9, false, nil), next, true)
	uncapped := cfg
	uncapped.MaxInflightDelta = -1
	if d := s.Decide(model, first, at(9, false, nil), uncapped); d.Order[0] != home {
		t.Fatalf("a replica without a fresh figure has no cap when the in-flight cap is disabled: %v", d.Order)
	}
	check("a replica without a fresh figure ignores its last one", first, at(0, false, map[string]int{home: margin + 1}), home, false)

	plain := ExtractRequest(map[string]any{"prompt": strings.Repeat("x", 5000)}, "/v1/completions", testSalt, cfg)
	plainOrder := rankedHosts(plain.Key, loadedBy(nil).Candidates)
	if d := s.Decide(model, plain, pendingBy(map[string]int{plainOrder[0]: margin + 1, plainOrder[1]: margin + 1}), cfg); !slices.Equal(d.Order, plainOrder) {
		t.Fatalf("a request that names no conversation has the in-flight cap alone, and its key's order %v: %v", plainOrder, d.Order)
	}

	// The moves the bound causes are counted at landing, and only where the
	// in-flight cap alone would have chosen another replica.
	byBound := counterDelta(t, PromptBoundMovesTotal, model)
	land := func(pool Pool) {
		d := s.Decide(model, first, pool, cfg)
		s.ObserveLanding(model, first, d, d.Order[0], cfg)
	}
	s.Decide(model, first, pendingBy(map[string]int{home: margin + 1}), cfg)
	land(pendingBy(nil))
	land(at(9, true, nil))
	if byBound() != 0 {
		t.Fatalf("%v moves counted for the bound: one decision without a landing, one request on its first replica, one moved by the in-flight cap", byBound())
	}
	land(pendingBy(map[string]int{home: margin + 1}))
	if byBound() != 1 {
		t.Fatalf("%v moves counted for a request the bound moved off its first replica, want 1", byBound())
	}

	shadow := cfg
	shadow.Mode = ModeShadow
	moved := counterDelta(t, LoadDemotionsTotal, model)
	s.Observe(model, first, pendingBy(map[string]int{home: margin + 1}), last, shadow)
	if moved() != 1 || byBound() != 2 {
		t.Fatalf("the shadow simulation must count the move the prompt-work cap would make: %v demotions, %v moves by the bound", moved(), byBound())
	}
}

func TestLaterTurn(t *testing.T) {
	user := map[string]any{"role": "user", "content": "hello"}
	for _, tt := range []struct {
		name, path string
		body       map[string]any
		want       bool
	}{
		{"chat first turn", "/v1/chat/completions", map[string]any{"messages": []any{map[string]any{"role": "system", "content": "sys"}, user}}, false},
		{"chat with a model message", "/v1/chat/completions", map[string]any{"messages": []any{user, map[string]any{"role": "assistant", "content": "answer"}, user}}, true},
		{"responses text input", "/v1/responses", map[string]any{"input": "hello"}, false},
		{"responses first turn", "/v1/responses", map[string]any{"input": []any{map[string]any{"role": "developer", "content": "sys"}, user}}, false},
		{"responses with a tool call", "/v1/responses", map[string]any{"input": []any{user, map[string]any{"type": "function_call", "name": "f"}}}, true},
		{"responses with reasoning", "/v1/responses", map[string]any{"input": []any{user, map[string]any{"type": "reasoning", "summary": []any{}}}}, true},
		{"responses with an item of no known kind", "/v1/responses", map[string]any{"input": []any{user, map[string]any{"type": "input_image", "image_url": "u"}, "text"}}, false},
		{"responses continuing a stored response", "/v1/responses", map[string]any{"input": []any{user}, "previous_response_id": "resp_1"}, true},
		{"completions", "/v1/completions", map[string]any{"prompt": "hello"}, false},
	} {
		if got := laterTurn(tt.body, tt.path); got != tt.want {
			t.Errorf("%s: later turn = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestPromptTokensCountText measures prompts the way the prompt-work cap
// does: by their text, and no further than the largest context.
func TestPromptTokensCountText(t *testing.T) {
	cfg := byConversation()
	cfg.MaxPendingTokens = 1000
	text := func(kind string, n int) map[string]any {
		return map[string]any{"type": kind, "text": strings.Repeat("t", n)}
	}
	image := "data:image/png;base64," + strings.Repeat("A", 4<<20)
	user := func(parts ...any) []any { return []any{map[string]any{"role": "user", "content": parts}} }
	for _, tt := range []struct {
		name, path string
		body       map[string]any
		want       int
	}{
		{"text and a 4 MiB image", "/v1/chat/completions", map[string]any{"messages": user(text("text", 8000), map[string]any{"type": "image_url", "image_url": map[string]any{"url": image}})}, 2000},
		{"response input with an image", "/v1/responses", map[string]any{"input": user(text("input_text", 8000), map[string]any{"type": "input_image", "image_url": image})}, 2000},
		{"text beyond the largest context", "/v1/chat/completions", map[string]any{"messages": user(text("text", 8*maxPromptTokens))}, maxPromptTokens},
		{"response input with a tool output", "/v1/responses", map[string]any{"input": append(user(text("input_text", 8000)),
			map[string]any{"type": "function_call_output", "call_id": "c", "output": strings.Repeat("o", 8000)})}, 4000},
		{"response input with a tool call", "/v1/responses", map[string]any{"input": append(user(text("input_text", 8000)),
			map[string]any{"type": "function_call", "call_id": "c", "arguments": strings.Repeat("a", 4000)})}, 3000},
		{"chat messages with a tool call", "/v1/chat/completions", map[string]any{"messages": append(user(text("text", 8000)),
			map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"function": map[string]any{"arguments": strings.Repeat("a", 4000)}}}})}, 3000},
		{"response input with a tool output in parts", "/v1/responses", map[string]any{"input": append(user(text("input_text", 8000)),
			map[string]any{"type": "function_call_output", "call_id": "c", "output": []any{text("input_text", 4000), map[string]any{"type": "input_image", "image_url": image}}})}, 3000},
	} {
		if got := ExtractRequest(tt.body, tt.path, testSalt, cfg).PromptTokens(); got != tt.want {
			t.Errorf("%s: the prompt counts for %d tokens, want %d", tt.name, got, tt.want)
		}
	}
	if got := ExtractRequest(map[string]any{"messages": user(text("text", 8000))}, "/v1/chat/completions", testSalt, byConversation()).PromptTokens(); got != 0 {
		t.Errorf("a model that does not cap by prompt work measures %d tokens, want none", got)
	}
	if got := (*Request)(nil).PromptTokens(); got != 0 {
		t.Errorf("no request counts for %d tokens, want none", got)
	}
}

func TestSettingsFromMaxPendingPromptTokens(t *testing.T) {
	oneKey := false
	if got := SettingsFrom(&config.CacheRouteConfig{Mode: "enforced", KeyByConversation: &oneKey, MaxPendingPromptTokens: 1000}).MaxPendingTokens; got != 0 {
		t.Fatalf("a model with one key must keep the in-flight cap alone, got %d", got)
	}
	if got := SettingsFrom(&config.CacheRouteConfig{Mode: "enforced", MaxPendingPromptTokens: 1000}).MaxPendingTokens; got != 1000 {
		t.Fatalf("max_pending_prompt_tokens must carry through, got %d", got)
	}
}

func TestHotConversationKeySpreadsOverItsSet(t *testing.T) {
	const threshold = 5
	s, _, _ := newTestShadow(t)
	model := "hot-" + t.Name()
	cfg := byConversation()
	cfg.SplitThresholdRPM = threshold
	path := "/v1/chat/completions"
	land := func(req *Request, pool Pool) (end func()) {
		t.Helper()
		d := s.Decide(model, req, pool, cfg)
		s.ObserveLanding(model, req, d, d.Order[0], cfg)
		return s.Begin(model, req)
	}
	first := func(req *Request, pool Pool) string {
		t.Helper()
		return s.Decide(model, req, pool, cfg).Order[0]
	}

	// Other conversations of the set raise its rate until it holds every
	// replica, each request ending before the next.
	for i := range 2*threshold + 1 {
		other := ExtractRequest(harnessBody("sys", fmt.Sprintf("another conversation %d", i)), path, testSalt, cfg)
		land(other, loadedBy(nil))()
	}

	slow := ExtractRequest(harnessBody("sys", "a slow conversation"), path, testSalt, cfg)
	slowHome := first(slow, loadedBy(nil))
	endSlow := land(slow, loadedBy(nil))
	if got := first(slow, loadedBy(map[string]int{slowHome: 1})); got != slowHome {
		t.Fatalf("a slow conversation with a request in flight must keep its replica %s, got %s", slowHome, got)
	}
	endSlow()

	shared := ExtractRequest(harnessBody("sys", "a first message that many requests share"), path, testSalt, cfg)
	home := first(shared, loadedBy(nil))
	for range threshold {
		land(shared, loadedBy(nil))()
	}
	busy := loadedBy(map[string]int{home: 1})
	if got := first(shared, busy); got != home {
		t.Fatalf("a fast conversation whose requests come one after the other must keep its replica %s, got %s", home, got)
	}

	// Every request has its own Request, so the one in flight and the one
	// that arrives beside it are two.
	inFlight := ExtractRequest(harnessBody("sys", "a first message that many requests share"), path, testSalt, cfg)
	spread := counterDelta(t, HotConversationPicksTotal, model)
	end := land(inFlight, loadedBy(nil))
	if spread() != 0 {
		t.Fatalf("%v requests counted as spread before any overlapped", spread())
	}
	if got := first(inFlight, busy); got != home {
		t.Fatalf("a request decided again while it is in flight, as on a retry, is not another request: want %s, got %s", home, got)
	}
	if got := first(shared, busy); got == home {
		t.Fatalf("a key at the split rate with a request in flight must take the least loaded replica of its set, not %s", home)
	}
	land(shared, busy)()
	if spread() != 1 {
		t.Fatalf("%v requests counted as spread, want the one that landed while another was in flight", spread())
	}
	end()
	if got := first(shared, busy); got != home {
		t.Fatalf("with no request in flight the key must be back on its replica %s, got %s", home, got)
	}
}

func TestSweepDropsIdleConversationKeys(t *testing.T) {
	s, clock, _ := newTestShadow(t)
	cfg := byConversation()
	path := "/v1/chat/completions"
	idle := ExtractRequest(harnessBody("sys", "an idle conversation"), path, testSalt, cfg)
	long := ExtractRequest(harnessBody("sys", "a conversation with a long request"), path, testSalt, cfg)
	s.Begin("m", idle)()
	end := s.Begin("m", long)

	clock.advance(talkRetention + time.Second)
	s.sweep()
	if len(s.talks) != 1 || s.talkOrder.Len() != 1 {
		t.Fatalf("the sweep must drop the idle key and keep the one in flight: %d keys, %d in order", len(s.talks), s.talkOrder.Len())
	}
	end()
	clock.advance(talkRetention + time.Second)
	s.sweep()
	if len(s.talks) != 0 || s.talkOrder.Len() != 0 {
		t.Fatalf("the sweep must drop a key once its request has ended and the retention has passed: %d keys, %d in order", len(s.talks), s.talkOrder.Len())
	}
}
