package cacheroute

import (
	"slices"
	"strings"
	"testing"

	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/tinfoilsh/confidential-model-router/config"
)

func workSettings() Settings {
	return SettingsFrom(&config.CacheRouteConfig{Mode: "enforced", PlaceByPromptWork: "observe"})
}

func message(role string, content any) map[string]any {
	return map[string]any{"role": role, "content": content}
}

func chat(messages ...any) map[string]any {
	return map[string]any{"model": "m", "messages": messages}
}

func TestOnlyAnEnforcedPoolPlacesByPromptWork(t *testing.T) {
	for _, tc := range []struct {
		mode, set string
		want      bool
	}{
		{"enforced", "observe", true},
		{"enforced", "", false},
		{"enforced", "off", false},
		{"enforced", "true", false},
		{"enforced", "enforce", true},
		{"shadow", "observe", false},
		{"off", "observe", false},
	} {
		if got := SettingsFrom(&config.CacheRouteConfig{Mode: tc.mode, PlaceByPromptWork: tc.set}).PlacesByWork; got != tc.want {
			t.Errorf("mode %s, place_by_prompt_work %q: places by work = %t, want %t", tc.mode, tc.set, got, tc.want)
		}
	}
	if SettingsFrom(nil).PlacesByWork {
		t.Error("a model without a cache route places by prompt work")
	}
}

func TestOnlyAPoolThatEnforcesThePlacementMovesByPromptWork(t *testing.T) {
	for _, tc := range []struct {
		mode, set string
		want      bool
	}{
		{"enforced", "enforce", true},
		{"enforced", "observe", false},
		{"enforced", "", false},
		{"shadow", "enforce", false},
		{"off", "enforce", false},
	} {
		if got := SettingsFrom(&config.CacheRouteConfig{Mode: tc.mode, PlaceByPromptWork: tc.set}).MovesByWork; got != tc.want {
			t.Errorf("mode %s, place_by_prompt_work %q: moves by work = %t, want %t", tc.mode, tc.set, got, tc.want)
		}
	}
	if SettingsFrom(nil).MovesByWork {
		t.Error("a model without a cache route moves by prompt work")
	}
}

func TestAnUnrecognizedPromptWorkSettingIsLoggedOnce(t *testing.T) {
	logger := log.StandardLogger()
	previous := logger.ReplaceHooks(make(log.LevelHooks))
	t.Cleanup(func() { logger.ReplaceHooks(previous) })
	hook := logtest.NewLocal(logger)
	model := "work-" + t.Name()
	t.Cleanup(func() { DropModel(model) })

	for _, tc := range []struct {
		set  string
		want int
	}{
		{"", 0},
		{"off", 0},
		{"observe", 0},
		{"enforce", 0},
		{"observ", 1},
		{"observ", 0},
		{"true", 1},
	} {
		hook.Reset()
		SetMode(model, &config.CacheRouteConfig{Mode: "enforced", PlaceByPromptWork: tc.set})
		logged := 0
		for _, entry := range hook.AllEntries() {
			if entry.Level == log.ErrorLevel && entry.Data["place_by_prompt_work"] == tc.set {
				logged++
			}
		}
		if logged != tc.want {
			t.Errorf("place_by_prompt_work %q: logged %d times as unrecognized, want %d", tc.set, logged, tc.want)
		}
	}
}

func TestTheSpreadOfAKeyIsLedByTheReplicaItStaysOn(t *testing.T) {
	s, _, _ := newTestShadow(t)
	model := "spread-" + t.Name()
	cfg := Settings{Mode: ModeEnforced, Retention: DefaultRetention, SplitThresholdRPM: DefaultSplitThresholdRPM, MaxInflightDelta: 4, StayAfterMove: true}
	req := &Request{Outcome: OutcomeKeyed, Key: testKey(42), PromptBytes: 512}
	ranking := rankedHosts(req.Key, loadedBy(nil).Candidates)
	home, second, third := ranking[0], ranking[1], ranking[2]
	if spread := s.Decide(model, req, loadedBy(nil), cfg).Spread(); !slices.Equal(spread, []string{home}) {
		t.Fatalf("a key at rest is spread over %v, want its home %s", spread, home)
	}
	// The load cap moves the key to the least loaded replica, where it
	// stays.
	moving := s.Decide(model, req, loadedBy(map[string]int{home: 9, second: 1}), cfg)
	s.ObserveLanding(model, req, moving, moving.Order[0], cfg)
	if spread := s.Decide(model, req, loadedBy(nil), cfg).Spread(); !slices.Equal(spread, []string{third}) {
		t.Errorf("a key that stays on %s is spread over %v", third, spread)
	}
}

func TestARequestIsReadForPromptWorkOnlyWhenItsModelPlacesByIt(t *testing.T) {
	body := chat(message("system", strings.Repeat("s", 3000)), message("user", strings.Repeat("u", 3000)), message("assistant", "a"))

	plain := ExtractRequest(body, "/v1/chat/completions", testSalt, SettingsFrom(&config.CacheRouteConfig{Mode: "enforced"}))
	if plain.Outcome != OutcomeKeyed || plain.PromptTokens != 0 || plain.Turns != nil || plain.Later || plain.NewTokens != 0 {
		t.Fatalf("without the setting: outcome %s, tokens %d, turns %v, later %t, new tokens %d", plain.Outcome, plain.PromptTokens, plain.Turns, plain.Later, plain.NewTokens)
	}

	placed := ExtractRequest(body, "/v1/chat/completions", testSalt, workSettings())
	// The bytes of the three messages' contents, roles and member names,
	// 3017 + 3015 + 21, at four bytes a token.
	if placed.PromptTokens != 1513 || len(placed.Turns) != 3 || !placed.Later || placed.NewTokens != 0 {
		t.Fatalf("with the setting: tokens %d, turns %v, later %t, new tokens %d", placed.PromptTokens, placed.Turns, placed.Later, placed.NewTokens)
	}
	if placed.Key != plain.Key || placed.PromptBytes != plain.PromptBytes {
		t.Fatal("the setting changed the routing key or the prompt size")
	}

	// A request without a salt has no caller to keep its prompts apart by:
	// its tokens are estimated and nothing else is kept of it.
	unkeyed := ExtractRequest(body, "/v1/chat/completions", "", workSettings())
	if unkeyed.Outcome != OutcomeNoSalt || unkeyed.PromptTokens != 1513 || unkeyed.Turns != nil || unkeyed.Later || unkeyed.NewTokens != 0 {
		t.Fatalf("no salt: outcome %s, tokens %d, turns %v, later %t, new tokens %d", unkeyed.Outcome, unkeyed.PromptTokens, unkeyed.Turns, unkeyed.Later, unkeyed.NewTokens)
	}
}

func TestMediaDoesNotCountAsPromptText(t *testing.T) {
	text := map[string]any{"type": "text", "text": strings.Repeat("t", 4000)}
	image := map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + strings.Repeat("A", 1<<20)}}
	audio := map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": strings.Repeat("B", 1<<20), "format": "wav"}}

	tokens := readPrompt(chat(message("user", []any{text, image, audio})), "/v1/chat/completions").tokens
	// The text part is 4012 bytes with its member names, the two media
	// parts 13 and 15 for their types, the message 15.
	if tokens != 1013 {
		t.Fatalf("tokens = %d, want 1013", tokens)
	}
}

func TestAPromptThatExtendsAnotherHasItsLastTurn(t *testing.T) {
	system, first := message("system", "be brief"), message("user", "first question")
	tools := []any{map[string]any{"type": "function", "function": map[string]any{"name": "lookup", "strict": true}}}
	withTools := func(body map[string]any) map[string]any {
		body["tools"] = tools
		return body
	}
	whole := func(body map[string]any, path string) uint64 {
		t.Helper()
		turns := readPrompt(body, path).turns
		if len(turns) == 0 {
			t.Fatal("no turns")
		}
		return turns[len(turns)-1]
	}
	earlier := whole(withTools(chat(system, first)), "/v1/chat/completions")

	turns := readPrompt(withTools(chat(system, first, message("assistant", "an answer"), message("user", "second question"))), "/v1/chat/completions").turns
	if len(turns) != 4 || turns[1] != earlier {
		t.Fatalf("turns %v do not hold the earlier prompt %d as their second", turns, earlier)
	}
	if slices.Contains(turns[2:], earlier) {
		t.Error("a longer prompt hashes as the earlier one")
	}

	for name, other := range map[string]map[string]any{
		"another first message": withTools(chat(system, message("user", "first questiom"))),
		"another role":          withTools(chat(system, message("developer", "first question"))),
		"no tools":              chat(system, first),
		"other tools":           map[string]any{"messages": []any{system, first}, "tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "lookup", "strict": false}}}},
	} {
		if whole(other, "/v1/chat/completions") == earlier {
			t.Errorf("%s: hashes as the earlier prompt", name)
		}
	}
	// The same strings in the same order, with a member inside the object
	// before it or after it.
	nested, flat := chat(map[string]any{"content": map[string]any{"a": map[string]any{"b": "x"}, "c": "y"}}), chat(map[string]any{"content": map[string]any{"a": map[string]any{"b": "x", "c": "y"}}})
	if whole(nested, "/v1/chat/completions") == whole(flat, "/v1/chat/completions") {
		t.Error("a member hashes the same inside and after the object before it")
	}

	// A missing value is not an absent one, and an empty list no empty
	// object.
	for name, pair := range map[string][2]any{
		"a null item":       {[]any{"a", nil}, []any{"a"}},
		"an empty content":  {[]any{}, map[string]any{}},
		"a list in a list":  {[]any{[]any{"a"}, "b"}, []any{[]any{"a", "b"}}},
		"a null and a text": {nil, ""},
	} {
		if whole(chat(message("user", pair[0])), "/v1/chat/completions") == whole(chat(message("user", pair[1])), "/v1/chat/completions") {
			t.Errorf("%s: two prompts hash the same", name)
		}
	}

	// An object's members are read in the order of their names: the same
	// prompt hashes the same however its maps are walked.
	for range 32 {
		if whole(withTools(chat(message("system", "be brief"), message("user", "first question"))), "/v1/chat/completions") != earlier {
			t.Fatal("the same prompt hashed differently")
		}
	}
}

func TestOnlyTheLatestMessagesAreTurns(t *testing.T) {
	var messages []any
	for i := range promptTurnsCap + 6 {
		messages = append(messages, message("user", strings.Repeat("m", i+1)))
	}
	turns := readPrompt(chat(messages...), "/v1/chat/completions").turns
	if len(turns) != promptTurnsCap {
		t.Fatalf("%d turns", len(turns))
	}
	shorter := readPrompt(chat(messages[:len(messages)-1]...), "/v1/chat/completions").turns
	if turns[len(turns)-2] != shorter[len(shorter)-1] {
		t.Error("the turn before the last is not the prompt without its last message")
	}
}

func TestPromptWorkReadsEachEndpointsPrompt(t *testing.T) {
	responses := map[string]any{
		"instructions": strings.Repeat("i", 400),
		"input": []any{
			map[string]any{"role": "user", "content": strings.Repeat("u", 400)},
			map[string]any{"type": "function_call", "call_id": "c", "name": "f", "arguments": "{}"},
		},
	}
	read := readPrompt(responses, "/v1/responses")
	// 400 bytes for the instructions, 415 for the message, 41 for the call.
	if read.tokens != 214 || len(read.turns) != 2 {
		t.Fatalf("responses: tokens %d, turns %v", read.tokens, read.turns)
	}
	other := map[string]any{"instructions": strings.Repeat("j", 400), "input": responses["input"]}
	if otherTurns := readPrompt(other, "/v1/responses").turns; otherTurns[1] == read.turns[1] {
		t.Error("responses: other instructions hash as the same prompt")
	}

	read = readPrompt(map[string]any{"prompt": strings.Repeat("p", 800)}, "/v1/completions")
	if read.tokens != 200 || len(read.turns) != 1 || read.later {
		t.Fatalf("completions: tokens %d, turns %v, later %t", read.tokens, read.turns, read.later)
	}
}

func TestALaterTurnIsToldByAnAnswerOfTheModel(t *testing.T) {
	question, answer := message("user", strings.Repeat("q", 400)), message("assistant", strings.Repeat("a", 400))
	// A message of 400 bytes is 415 with its role and member names, a tool
	// result of 800 bytes 815.
	result := message("tool", strings.Repeat("r", 800))
	for _, tc := range []struct {
		name, path string
		body       map[string]any
		later      bool
		newTokens  int
	}{
		{"a first turn", "/v1/chat/completions", chat(message("system", "be brief"), question), false, 0},
		{"a turn after an answer", "/v1/chat/completions", chat(question, answer, question), true, 103},
		{"a tool result after a call", "/v1/chat/completions", chat(question, answer, question, message("assistant", nil), result), true, 203},
		{"an answer last", "/v1/chat/completions", chat(question, answer), true, 0},
		{"a Responses input with an assistant message", "/v1/responses", map[string]any{"input": []any{question, answer, question}}, true, 103},
		{"a Responses input with a function call", "/v1/responses", map[string]any{"input": []any{question, map[string]any{"type": "function_call", "call_id": "c", "name": "f", "arguments": "{}"}, question, question}}, true, 207},
		{"a Responses input with a reasoning item", "/v1/responses", map[string]any{"input": []any{question, map[string]any{"type": "reasoning", "summary": []any{}}, question}}, true, 103},
		{"a Responses input of one text", "/v1/responses", map[string]any{"input": "assistant"}, false, 0},
		{"a completion prompt", "/v1/completions", map[string]any{"prompt": "assistant: " + strings.Repeat("p", 400)}, false, 0},
	} {
		read := readPrompt(tc.body, tc.path)
		if read.later != tc.later || tc.later && read.newTokens != tc.newTokens {
			t.Errorf("%s: later %t with %d new tokens, want %t with %d", tc.name, read.later, read.newTokens, tc.later, tc.newTokens)
		}
	}
}
