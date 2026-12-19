package cacheroute

import (
	"encoding/hex"
	"slices"
	"strings"
	"testing"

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

// conversationKeys extracts the set key and the conversation key of a body.
func conversationKeys(t *testing.T, body map[string]any, path string) (set, conversation Key) {
	t.Helper()
	req := ExtractRequest(body, path, testSalt, byConversation())
	if req.Outcome != OutcomeKeyed || req.conversation == nil {
		t.Fatalf("fixture not keyed by conversation: %s", req.Outcome)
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
	_, sameName := conversationKeys(t, withCacheKey(harnessBody("sys", "second conversation"), "k"), chat)
	if namedSet != set {
		t.Error("prompt_cache_key must not move the set key")
	}
	if named == first || named != sameName {
		t.Error("prompt_cache_key must name the conversation in place of the first user message")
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
	if conversation != set {
		t.Error("a completions prompt has no conversation: the set key must take its place")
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
	if conversation == set {
		t.Error("the first user message of a whole input must name the conversation")
	}
	for _, turn := range []string{"second turn", "third turn"} {
		if storedSet, stored := conversationKeys(t, response(turn, "resp_1"), "/v1/responses"); storedSet != set || stored != set {
			t.Errorf("%s: an input that continues a stored response must be keyed by its set alone", turn)
		}
	}
}

// TestDeriveKeysPinned pins the construction of both keys against a
// hand-framed reference and against goldens from an independent
// implementation (Python hashlib): changing it re-homes every key of the
// models that key by conversation.
func TestDeriveKeysPinned(t *testing.T) {
	const secret = "test-routing-secret-0123456789abcdef"
	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": "sys prompt"},
			map[string]any{"role": "user", "content": "user prompt"},
		},
	}
	settings := Settings{Mode: ModeShadow, MinPromptBytes: 1, Secret: secret, KeyByConversation: true}
	lp := func(s string) string {
		n := len(s)
		return string([]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}) + s
	}
	wantSet := Key(cachesalt.Sum(setKeyDomainTag, secret, testSalt, "", lp("sys prompt")))

	for _, tt := range []struct {
		name               string
		body               map[string]any
		want               Key
		golden             string
		goldenConversation string
	}{
		{
			"first user message", body,
			Key(cachesalt.Sum(conversationKeyDomainTag, string(wantSet[:]), "", lp("user prompt"), "11")),
			"b2858463d6696af23c9f6ab5176dd06879cc02c73d3be064ad37d0949b73570b",
			"5c5fe815aa34a28b08af1620094839079b2f9bb76b67c855c5e437339b77517b",
		},
		{
			"prompt_cache_key", withCacheKey(body, "group-1"),
			Key(cachesalt.Sum(conversationKeyDomainTag, string(wantSet[:]), "group-1", "", "")),
			"b2858463d6696af23c9f6ab5176dd06879cc02c73d3be064ad37d0949b73570b",
			"3a19c6ccd31762ece60c04f63fc2a2fe80a3586f7dab16681496e93180c4b89a",
		},
	} {
		got := ExtractRequest(tt.body, "/v1/chat/completions", testSalt, settings)
		if got.Outcome != OutcomeKeyed || got.conversation == nil {
			t.Fatalf("%s: not keyed by conversation: %s", tt.name, got.Outcome)
		}
		if got.Key != wantSet || *got.conversation != tt.want {
			t.Fatalf("%s: keys = %x, %x, want hand-framed %x, %x", tt.name, got.Key, *got.conversation, wantSet, tt.want)
		}
		if set, conversation := hex.EncodeToString(got.Key[:]), hex.EncodeToString(got.conversation[:]); set != tt.golden || conversation != tt.goldenConversation {
			t.Fatalf("%s: keys = %s, %s, want golden %s, %s", tt.name, set, conversation, tt.golden, tt.goldenConversation)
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

func TestSetStaysWhereTheLoadCapMovedIt(t *testing.T) {
	s, _, _ := newTestShadow(t)
	model := "conversation-" + t.Name()
	cfg := byConversation()
	cfg.StayAfterMove = true
	turn := func(conversation string) *Request {
		return ExtractRequest(harnessBody("sys", conversation), "/v1/chat/completions", testSalt, cfg)
	}
	setOrder := rankedHosts(turn("1").Key, hosts("a", "b", "c"))

	moving := s.Decide(model, turn("1"), loadedBy(map[string]int{setOrder[0]: 9, setOrder[2]: 1}), cfg)
	if moving.Order[0] != setOrder[1] || !moving.demoted {
		t.Fatalf("the cap must move the request to the next replica of the set key's order %s: %v demoted=%v", setOrder[1], moving.Order, moving.demoted)
	}
	s.ObserveLanding(model, turn("1"), moving, moving.Order[0], cfg)
	if d := s.Decide(model, turn("2"), loadedBy(nil), cfg); d.Order[0] != setOrder[1] {
		t.Fatalf("the replica the cap moved the set to must serve its other conversations too: %v", d.Order)
	}
}

func TestSettingsFromKeyByConversation(t *testing.T) {
	if SettingsFrom(nil).KeyByConversation || SettingsFrom(&config.CacheRouteConfig{Mode: "enforced"}).KeyByConversation {
		t.Fatal("a model must keep its one key unless it says otherwise")
	}
	if !SettingsFrom(&config.CacheRouteConfig{Mode: "shadow", KeyByConversation: true}).KeyByConversation {
		t.Fatal("key_by_conversation must carry through")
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
	check("no replica within the cap keeps the request home", first, pendingBy(map[string]int{home: 9 * margin, next: 9 * margin, last: 9 * margin}), home, false)
	if d := s.Decide(model, first, pendingBy(map[string]int{next: margin + 1}), cfg); !slices.Equal(d.Order, []string{home, last, next}) {
		t.Fatalf("a replica over the cap must sink below those within it: %v", d.Order)
	}

	// Nine requests in flight are over the in-flight cap of four.
	busy := pendingBy(nil)
	stale := pendingBy(map[string]int{home: margin + 1})
	for i, c := range busy.Candidates {
		if c.Host == home {
			busy.Candidates[i].InFlight = 9
			stale.Candidates[i].PendingKnown = false
		}
	}
	check("a fresh figure replaces the in-flight cap", first, busy, home, false)
	check("a replica without a fresh figure ignores its last one", first, stale, home, false)
	for i := range busy.Candidates {
		busy.Candidates[i].PendingKnown = false
	}
	check("a replica without a fresh figure keeps the in-flight cap", first, busy, next, true)
	uncapped := cfg
	uncapped.MaxInflightDelta = -1
	if d := s.Decide(model, first, stale, uncapped); d.Order[0] != home {
		t.Fatalf("a replica without a fresh figure has no cap when the in-flight cap is disabled: %v", d.Order)
	}

	shadow := cfg
	shadow.Mode = ModeShadow
	moved := counterDelta(t, LoadDemotionsTotal, model)
	s.Observe(model, first, pendingBy(map[string]int{home: margin + 1}), last, shadow)
	if moved() != 1 {
		t.Fatal("the shadow simulation must count the move the prompt-work cap would make")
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

func TestPromptTokens(t *testing.T) {
	for bytes, want := range map[int]int{4000: 1000, 8 * maxPromptTokens: maxPromptTokens} {
		if got := (&Request{PromptBytes: bytes}).PromptTokens(); got != want {
			t.Errorf("a prompt of %d bytes counts for %d tokens, want %d", bytes, got, want)
		}
	}
	if got := (*Request)(nil).PromptTokens(); got != 0 {
		t.Errorf("no request counts for %d tokens, want none", got)
	}
}

func TestSettingsFromMaxPendingPromptTokens(t *testing.T) {
	if got := SettingsFrom(&config.CacheRouteConfig{Mode: "enforced", MaxPendingPromptTokens: 1000}).MaxPendingTokens; got != 0 {
		t.Fatalf("a model with one key must keep the in-flight cap alone, got %d", got)
	}
	if got := SettingsFrom(&config.CacheRouteConfig{Mode: "enforced", KeyByConversation: true, MaxPendingPromptTokens: 1000}).MaxPendingTokens; got != 1000 {
		t.Fatalf("max_pending_prompt_tokens must carry through, got %d", got)
	}
}
