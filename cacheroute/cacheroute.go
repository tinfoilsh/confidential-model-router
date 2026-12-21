// Package cacheroute implements cache-aware replica routing: it derives a
// routing key from the parsed request body, ranks a model's replicas with
// rendezvous hashing, and — per pool — either only measures what routing
// would have done (shadow) or drives replica selection (enforced, via
// Shadow.Decide feeding the manager's selectors).
//
// The router's only telemetry channel is Prometheus, so everything the
// pipeline learns is exported as aggregate metrics over closed label sets.
// Per-key state stays in process memory; a routing key, or anything derived
// from one, must never appear in a label or log line.
package cacheroute

import (
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/tinfoilsh/confidential-model-router/cachesalt"
	"github.com/tinfoilsh/confidential-model-router/config"
)

// KeyDomainTag namespaces routing-key derivation. Tags are hashed unframed,
// so no tag in the router may be a prefix of another.
const KeyDomainTag = "tinfoil/route-key/v1"

// setKeyDomainTag and conversationKeyDomainTag namespace the two keys of a
// model that keys by conversation (see deriveKeys).
const (
	setKeyDomainTag          = "tinfoil/route-set-key/v1"
	conversationKeyDomainTag = "tinfoil/route-conversation-key/v1"
)

// keySecret is the process-wide routing secret (see SetSecret), stored
// atomically so startup wiring can't race request handling.
var keySecret atomic.Value // string

// SetSecret installs the process-wide secret mixed into routing keys.
// Every other derivation input is known to the caller who sent the request;
// the secret is what keeps key→replica placement from being computable
// offline. It must be identical across all router replicas — instances
// that disagree silently derive different keys for the same request — and
// changing it re-homes every key.
func SetSecret(secret string) {
	keySecret.Store(secret)
}

// currentSecret returns the installed routing secret, "" when none.
func currentSecret() string {
	s, _ := keySecret.Load().(string)
	return s
}

// prefixWindowCap bounds how much prompt prefix feeds the routing key
// (~256 tokens). A routing hint only: the engine's byte-exact prefix cache
// remains the correctness boundary.
const prefixWindowCap = 1024

// frameHeaderLen is the length prefix of each flattened leaf (see
// appendFramed). A flattening that fills its window stops once no header and
// byte fit, so it can end up to frameHeaderLen bytes short of the window.
const frameHeaderLen = 4

// conversationWindowCap bounds how much of the first user message feeds the
// conversation key. The message's whole length is hashed beside the window,
// so the cost of the key does not grow with the message.
const conversationWindowCap = 16 * prefixWindowCap

// promptBytesPerToken converts a prompt's size in bytes to the tokens an
// engine counts, for the prompt-work cap. maxPromptTokens is the largest
// context served: one request counts for no more, however large its body.
const (
	promptBytesPerToken = 4
	maxPromptTokens     = 1 << 20
)

const (
	// DefaultRetention is the assumed KV-retention window: a replica that
	// served a key within it is assumed still warm for that key.
	DefaultRetention = 10 * time.Minute
	// DefaultMinPromptBytes is the eligibility floor: shorter prompts
	// aren't worth pinning to a replica.
	DefaultMinPromptBytes = 4096
	// DefaultSplitThresholdRPM is the per-key request rate that adds one
	// replica to a hot key's warm set (OpenAI splits at ~15 rpm).
	DefaultSplitThresholdRPM = 15
)

// Mode is a model's cache-route rollout state.
type Mode string

const (
	// ModeOff disables the pipeline entirely.
	ModeOff Mode = "off"
	// ModeShadow computes and meters routing decisions without acting.
	ModeShadow Mode = "shadow"
	// ModeEnforced acts on routing decisions: keyed requests are served
	// by their cache-aware pick instead of a random replica.
	ModeEnforced Mode = "enforced"
)

// resolveMode maps a raw config string to a mode. Unknown values resolve to
// off.
func resolveMode(raw string) Mode {
	switch Mode(raw) {
	case ModeShadow:
		return ModeShadow
	case ModeEnforced:
		return ModeEnforced
	default:
		return ModeOff
	}
}

// Settings are a model's resolved cache-route knobs.
type Settings struct {
	Mode              Mode
	Retention         time.Duration // how long a replica stays warm for a key
	MinPromptBytes    int           // eligibility floor on whole-prompt bytes
	SplitThresholdRPM float64       // per-key rpm per replica of warm set
	MaxInflightDelta  int           // load cap on warm picks; negative = disabled
	StayAfterMove     bool          // a key keeps the replica the load cap moved it to
	KeyByConversation bool          // a set key and a conversation key instead of one key
	MaxPendingTokens  int           // prompt-work cap on a first turn; zero = in-flight cap alone
	SpeedWeights      Mode          // replicas share keys by measured speed: off, metered only, or acted on
	Secret            string        // routing secret from SetSecret; "" when none installed
}

// SettingsFrom resolves a config block (nil means unconfigured), applying
// defaults for zero fields.
func SettingsFrom(c *config.CacheRouteConfig) Settings {
	s := Settings{
		Mode:              ModeOff,
		SpeedWeights:      ModeOff,
		Retention:         DefaultRetention,
		MinPromptBytes:    DefaultMinPromptBytes,
		SplitThresholdRPM: DefaultSplitThresholdRPM,
		MaxInflightDelta:  -1,
		Secret:            currentSecret(),
	}
	if c == nil {
		return s
	}
	s.Mode = resolveMode(c.Mode)
	if c.RetentionWindowMinutes > 0 {
		s.Retention = time.Duration(c.RetentionWindowMinutes) * time.Minute
	}
	if c.MinPromptBytes > 0 {
		s.MinPromptBytes = c.MinPromptBytes
	}
	if c.SplitThresholdRPM > 0 {
		s.SplitThresholdRPM = c.SplitThresholdRPM
	}
	s.MaxInflightDelta = c.InflightDelta()
	// A conversation's replica follows from its key, so no move is kept.
	s.KeyByConversation = c.KeysByConversation()
	s.StayAfterMove = c.StayAfterMove && !s.KeyByConversation
	if s.KeyByConversation && c.MaxPendingPromptTokens > 0 {
		s.MaxPendingTokens = c.MaxPendingPromptTokens
	}
	s.SpeedWeights = resolveMode(c.SpeedWeights)
	return s
}

// Outcome classifies a request for the eligibility funnel
// (router_cache_route_requests_total). Closed set; dashboards depend on it.
type Outcome string

const (
	// OutcomeKeyed: a routing key was derived and the full pipeline ran.
	OutcomeKeyed Outcome = "keyed"
	// OutcomeNoSalt: no injected cache_salt, which is a routing-key
	// component — no salt means no cache-aware routing.
	OutcomeNoSalt Outcome = "no_salt"
	// OutcomeNoPrefix: no prompt fields to key on.
	OutcomeNoPrefix Outcome = "no_prefix"
	// OutcomeBelowFloor: prompt under the floor with no prompt_cache_key.
	OutcomeBelowFloor Outcome = "below_floor"
	// OutcomePoolTooSmall: fewer than two configured replicas.
	OutcomePoolTooSmall Outcome = "pool_too_small"
	// OutcomeError: the shadow path panicked and was recovered. Must stay
	// ≈ 0.
	OutcomeError Outcome = "error"
)

// Key is a derived routing key. Internal to the router: never sent
// downstream, logged, or used as a metric label.
type Key [32]byte

// Request is the shadow pipeline's view of one request, produced by
// ExtractRequest at body-parse time and consumed by Shadow.Observe after
// replica selection.
type Request struct {
	// Outcome is the funnel classification; Key is meaningful only when
	// Outcome is OutcomeKeyed.
	Outcome Outcome
	Key     Key
	// PromptBytes approximates whole-prompt size (tools + all message
	// contents): the eligibility-floor input and the weight for the
	// byte-weighted reuse metrics.
	PromptBytes int

	// conversation is the key whose rendezvous order the request walks
	// inside the set of Key, when the model keys by conversation and the
	// request names one. Nil otherwise.
	conversation *Key
	// pendingBound is the most prompt tokens a replica may have still to
	// compute and be within the load cap for this request. Zero when the
	// in-flight cap alone applies.
	pendingBound int
	// promptTokens estimates the prompt in engine tokens for a model that
	// caps by prompt work: its text, at promptBytesPerToken, and at most
	// maxPromptTokens.
	promptTokens int
	// hot is set by the tracker when the conversation key is busier than
	// one conversation (see Shadow.hotLocked): the request is then placed
	// as if it named no conversation.
	hot bool
	// begun is set by Shadow.Begin while the request is counted among the
	// requests in flight of its conversation key.
	begun bool
	// boundMoved is set by pick when the bound gave the request another
	// replica than the in-flight cap alone would have.
	boundMoved bool
	// weights are the pool's speed weights when they place the request (see
	// speedWeights). Nil for the unweighted order.
	weights map[string]float64

	elapsed time.Duration // extraction cost, folded into ComputeSeconds
}

// ExtractRequest classifies a parsed OpenAI-compatible body and, when
// eligible, derives its routing key. salt is the cache_salt string the
// router injected ("" when none). It never fails: panics are recovered into
// OutcomeError and malformed shapes classify as ineligible. Call it after
// the body is final (post file-input rewriting, post salt injection) so the
// window reflects what the engine will see.
func ExtractRequest(body map[string]any, path, salt string, s Settings) (req *Request) {
	start := time.Now()
	req = &Request{Outcome: OutcomeError}
	defer func() {
		if r := recover(); r != nil {
			req.Outcome = OutcomeError
		}
		req.elapsed = time.Since(start)
	}()

	promptCacheKey, _ := body["prompt_cache_key"].(string)
	tools, system, user := promptFields(body, path)
	req.PromptBytes = promptLen(body, path, tools)
	if s.MaxPendingTokens > 0 {
		req.promptTokens = min((req.PromptBytes+textDelta(promptHistory(body, path)))/promptBytesPerToken, maxPromptTokens)
	}

	switch {
	case salt == "":
		req.Outcome = OutcomeNoSalt
	case tools == nil && system == nil && user == nil && promptCacheKey == "":
		req.Outcome = OutcomeNoPrefix
	case req.PromptBytes < s.MinPromptBytes && promptCacheKey == "":
		// An explicit prompt_cache_key makes a request eligible
		// regardless of size.
		req.Outcome = OutcomeBelowFloor
	case s.KeyByConversation:
		req.Outcome = OutcomeKeyed
		switch {
		case path == "/v1/completions":
			// A bare prompt opens no conversation: its prefix names the set.
			system, user = user, nil
		case path == "/v1/responses" && body["previous_response_id"] != nil:
			// The input continues a stored response, so it holds the latest
			// turn and not the first.
			user = nil
		}
		req.Key, req.conversation = deriveKeys(s.Secret, salt, promptCacheKey, tools, system, user)
		if s.MaxPendingTokens > 0 && !laterTurn(body, path) {
			// The replica the keys point to is taken to hold a later turn's
			// prompt, and an engine that prefills a long prompt in parts
			// computes the short rest beside its pending work, so moving
			// the turn would cost its whole prompt again.
			req.pendingBound = s.MaxPendingTokens
		}
	default:
		req.Outcome = OutcomeKeyed
		req.Key = deriveKey(s.Secret, salt, promptCacheKey, tools, system, user)
	}
	return req
}

// deriveKey computes
//
//	Sum(tag, secret, salt, prompt_cache_key, tools, system, first user message)
//
// with the three prompt fields flattened and capped to prefixWindowCap
// across their total. Sum length-prefixes every field, so boundaries can't
// shift; an uninstalled secret contributes lp(""). The construction is
// pinned by test vectors: changing any detail re-homes every key, a
// fleet-wide cache cold-start once routing acts.
func deriveKey(secret, salt, promptCacheKey string, tools, system, user any) Key {
	budget := prefixWindowCap
	toolsB := flattenValue(tools, budget)
	budget -= len(toolsB)
	systemB := flattenValue(system, budget)
	budget -= len(systemB)
	userB := flattenValue(user, budget)
	return Key(cachesalt.Sum(KeyDomainTag, secret, salt, promptCacheKey, string(toolsB), string(systemB), string(userB)))
}

// deriveKeys computes the two keys of a model that keys by conversation:
//
//	set          = Sum(set tag, secret, salt, tools, system)
//	conversation = Sum(conversation tag, set, prompt_cache_key, first user message, its length)
//
// tools and system are flattened and capped to prefixWindowCap each, so
// large tool definitions leave the system prompt its own window. The
// prompt_cache_key and the first user message name the conversation, each
// when present: a changed first message invalidates what is cached after the
// shared prefix anyway, and it separates conversations that share a key. The
// message is flattened up to conversationWindowCap and hashed with the length
// of the whole message. A request with neither has the set key alone. When
// tools and system do not fill one window together, too little is shared for
// a set: the conversation key is the request's one key, ranked over the whole
// pool.
func deriveKeys(secret, salt, promptCacheKey string, tools, system, user any) (key Key, conversation *Key) {
	toolsB, systemB := flattenValue(tools, prefixWindowCap), flattenValue(system, prefixWindowCap)
	set := Key(cachesalt.Sum(setKeyDomainTag, secret, salt, string(toolsB), string(systemB)))
	if promptCacheKey == "" && user == nil {
		return set, nil
	}
	var window, length string
	if user != nil {
		window, length = string(flattenValue(user, conversationWindowCap)), strconv.Itoa(valueLen(user))
	}
	named := Key(cachesalt.Sum(conversationKeyDomainTag, string(set[:]), promptCacheKey, window, length))
	if len(toolsB)+len(systemB) < prefixWindowCap-frameHeaderLen {
		return named, &named
	}
	return set, &named
}

// promptFields pulls the routing-relevant fields out of the parsed body in
// prompt-render order (tools → system → first user message), per endpoint
// shape. Keying on parsed fields rather than raw body bytes keeps volatile
// non-prompt content (sampling params, marshaler field order) out of the
// key. A missing field is nil.
func promptFields(body map[string]any, path string) (tools, system, user any) {
	tools = body["tools"]

	switch path {
	case "/v1/responses":
		system = body["instructions"]
		switch input := body["input"].(type) {
		case string:
			user = input
		case []any:
			user = firstMessageContent(input, "user")
		}
	case "/v1/completions":
		user = body["prompt"]
	default: // /v1/chat/completions and anything chat-shaped
		if messages, ok := body["messages"].([]any); ok {
			// Clients use either role for the system prompt.
			system = firstMessageContent(messages, "system", "developer")
			user = firstMessageContent(messages, "user")
		}
	}
	return tools, system, user
}

// PromptTokens estimates the request's prompt in engine tokens, zero for no
// request and for a model that does not cap by prompt work.
func (req *Request) PromptTokens() int {
	if req == nil {
		return 0
	}
	return req.promptTokens
}

// promptHistory returns the request's messages, or the input items of a
// response request.
func promptHistory(body map[string]any, path string) []any {
	history := body["messages"]
	if path == "/v1/responses" {
		history = body["input"]
	}
	items, _ := history.([]any)
	return items
}

// textDelta is what the text of the history adds to what promptLen counts:
// the calls of tools and their output, which are not content, less the
// content parts that carry no text (images, audio, files), whose bytes are
// not the tokens an engine computes.
func textDelta(history []any) int {
	n := 0
	for _, item := range history {
		message, _ := item.(map[string]any)
		n += valueLen(message["tool_calls"]) + valueLen(message["arguments"]) + textLen(message["output"])
		n += textLen(message["content"]) - valueLen(message["content"])
	}
	return n
}

// textLen sums the text of a message content or of a tool output: the string
// itself, or the text members of its parts.
func textLen(v any) int {
	parts, ok := v.([]any)
	if !ok {
		text, _ := v.(string)
		return len(text)
	}
	n := 0
	for _, part := range parts {
		p, _ := part.(map[string]any)
		n += valueLen(p["text"])
	}
	return n
}

// laterTurn reports whether the request continues a conversation. It stands
// for "the replica the keys point to already holds this prompt's prefix",
// which this router reads from the body: the history holds a message, a tool
// call or reasoning of the model, or the request continues a stored
// response. A caller that cannot read bodies needs its own form of the test.
func laterTurn(body map[string]any, path string) bool {
	if path == "/v1/responses" && body["previous_response_id"] != nil {
		return true
	}
	return slices.ContainsFunc(promptHistory(body, path), func(item any) bool {
		message, _ := item.(map[string]any)
		return message["role"] == "assistant" || message["type"] == "function_call" || message["type"] == "reasoning"
	})
}

// firstMessageContent returns the content of the first message whose role is
// one of roles, or nil.
func firstMessageContent(messages []any, roles ...string) any {
	for _, m := range messages {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		role, _ := msg["role"].(string)
		for _, want := range roles {
			if role == want {
				return msg["content"]
			}
		}
	}
	return nil
}

// promptLen approximates whole-prompt size — tools plus all message
// contents — by summing reachable string bytes. A size proxy for the floor
// threshold, not a token count.
func promptLen(body map[string]any, path string, tools any) int {
	n := valueLen(tools)
	switch path {
	case "/v1/responses":
		n += valueLen(body["instructions"])
		n += messageContentLen(body["input"])
	case "/v1/completions":
		n += valueLen(body["prompt"])
	default:
		n += messageContentLen(body["messages"])
	}
	return n
}

// messageContentLen sums valueLen over each message's content field;
// non-list shapes are measured directly.
func messageContentLen(v any) int {
	list, ok := v.([]any)
	if !ok {
		return valueLen(v)
	}
	n := 0
	for _, m := range list {
		if msg, ok := m.(map[string]any); ok {
			n += valueLen(msg["content"])
		}
	}
	return n
}

// valueLen sums the string bytes reachable from v without building
// anything.
func valueLen(v any) int {
	switch x := v.(type) {
	case string:
		return len(x)
	case []any:
		n := 0
		for _, e := range x {
			n += valueLen(e)
		}
		return n
	case map[string]any:
		n := 0
		for _, e := range x {
			n += valueLen(e)
		}
		return n
	default:
		return 0
	}
}

// flattenValue renders a parsed JSON value into deterministic bytes for the
// prefix window, spending at most budget. It replaces json.Marshal for one
// reason: boundedness — a multimodal message can carry megabytes of inline
// image data, and the walk must stop at the budget rather than marshal the
// whole value first.
func flattenValue(v any, budget int) []byte {
	if budget <= 0 {
		return nil
	}
	buf := make([]byte, 0, min(budget, 256))
	buf = appendFlattened(buf, v, budget)
	return buf
}

// appendFlattened appends v's flattening to buf, never growing past budget.
// Determinism is load-bearing: map keys visit in sorted order, every
// element is length-prefixed so boundaries can't shift, and scalars render
// via strconv.
func appendFlattened(buf []byte, v any, budget int) []byte {
	if len(buf) >= budget {
		return buf
	}
	switch x := v.(type) {
	case nil:
		// A missing field contributes nothing.
	case string:
		buf = appendFramed(buf, x, budget)
	case bool:
		buf = appendFramed(buf, strconv.FormatBool(x), budget)
	case float64:
		buf = appendFramed(buf, strconv.FormatFloat(x, 'g', -1, 64), budget)
	case []any:
		for _, e := range x {
			if len(buf) >= budget {
				break
			}
			buf = appendFlattened(buf, e, budget)
		}
	case map[string]any:
		for _, k := range sortedKeys(x) {
			if len(buf) >= budget {
				break
			}
			buf = appendFramed(buf, k, budget)
			buf = appendFlattened(buf, x[k], budget)
		}
	default:
		// json.Number renders via String(); anything else contributes
		// nothing.
		if s, ok := v.(interface{ String() string }); ok {
			buf = appendFramed(buf, s.String(), budget)
		}
	}
	return buf
}

// appendFramed appends lp(s) = uint32_be(len(s)) ‖ s, truncating s so the
// frame fits the budget. Truncating BEFORE framing is load-bearing twice:
// the header encodes the window-visible length, so bytes beyond the window
// can never influence the key (a growing prompt with a stable prefix must
// keep its key), and a multi-megabyte leaf costs at most the window, never a
// full copy.
func appendFramed(buf []byte, s string, budget int) []byte {
	room := budget - len(buf) - 4
	if room <= 0 {
		return buf
	}
	if len(s) > room {
		s = s[:room]
	}
	n := uint32(len(s))
	buf = append(buf, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
	return append(buf, s...)
}

// sortedKeys returns m's keys sorted, for deterministic traversal.
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
