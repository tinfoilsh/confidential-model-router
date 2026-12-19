package cacheroute

import (
	"encoding/hex"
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

func TestSettingsFromKeyByConversation(t *testing.T) {
	if SettingsFrom(nil).KeyByConversation || SettingsFrom(&config.CacheRouteConfig{Mode: "enforced"}).KeyByConversation {
		t.Fatal("a model must keep its one key unless it says otherwise")
	}
	if !SettingsFrom(&config.CacheRouteConfig{Mode: "shadow", KeyByConversation: true}).KeyByConversation {
		t.Fatal("key_by_conversation must carry through")
	}
}
