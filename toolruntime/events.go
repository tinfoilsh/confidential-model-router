package toolruntime

import (
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/tinfoilsh/confidential-model-router/toolruntime/citations"
)

// Tinfoil-event marker constants. The router emits opt-in progress
// markers for router-owned tool calls (web search, fetch) by wrapping a
// JSON payload in `<tinfoil-event>...</tinfoil-event>` tags carried
// inside the assistant text stream. Every carrier is a spec-conformant
// frame (chat delta content, response.output_text.delta, or final
// assistant message text) so OpenAI SDKs that do not recognize the tags
// simply render them as text. Clients that do recognize the tags strip
// them with a single regex before rendering. The marker is only emitted
// when the caller opts in via the tinfoilEventsHeader request header.
const (
	tinfoilEventsHeader     = "X-Tinfoil-Events"
	tinfoilEventsWebSearch  = "web_search"
	tinfoilEventOpenTag     = "<tinfoil-event>"
	tinfoilEventCloseTag    = "</tinfoil-event>"
	tinfoilEventPayloadType = "tinfoil.web_search_call"
)

// ---------------------------------------------------------------------------
// Tool-call recording
// ---------------------------------------------------------------------------

// toolCallLog accumulates the router-owned tool calls executed during a
// request so finalize can surface them as tinfoil-event markers (Chat)
// or spec-defined output items (Responses). It is intentionally separate
// from citationState, which tracks URL sources for annotation matching.
type toolCallLog struct {
	records []toolCallRecord
}

// record appends a completed tool call.
func (l *toolCallLog) record(r toolCallRecord) {
	if l == nil {
		return
	}
	l.records = append(l.records, r)
}

// list returns the recorded tool calls, or nil if the log is nil.
func (l *toolCallLog) list() []toolCallRecord {
	if l == nil {
		return nil
	}
	return l.records
}

// webSearchCalls counts the recorded search/fetch calls. Failed calls are
// included because the websearch service reports the session before running
// the tool, so a failed search is still a billed one.
func (l *toolCallLog) webSearchCalls() int {
	count := 0
	for _, record := range l.list() {
		if isWebSearchTool(record.name) {
			count++
		}
	}
	return count
}

// piiFilterCalls counts endpoint billing receipts, including completed
// inference followed by a failed search. A detection flag is not a receipt.
func (l *toolCallLog) piiFilterCalls() int {
	count := 0
	for _, record := range l.list() {
		count += record.piiBilling.calls
	}
	return count
}

type serviceBilling struct {
	calls   int
	unknown bool
}

const piiFilterRequestsField = "pii_filter_requests"

func piiBillingFromStructured(name string, structured any, callErr error) serviceBilling {
	if !isRouterSearchToolName(name) {
		return serviceBilling{}
	}
	content, _ := structured.(map[string]any)
	if value, present := content[piiFilterRequestsField]; present {
		// One search invokes the filter at most once. JSON numbers must be integers.
		switch value {
		case 0, float64(0):
			return serviceBilling{}
		case 1, float64(1):
			return serviceBilling{calls: 1}
		default:
			return serviceBilling{unknown: true}
		}
	}
	checked, _ := content["pii_checked"].(bool)
	return serviceBilling{unknown: checked || callErr != nil}
}

// toolCallRecord captures a tool call the router made on the user's behalf,
// used to surface web_search_call progress items to clients. errorReason
// carries the tool-side error message when the call failed so terminal
// web_search_call items can honestly report status:"failed" instead of
// silently claiming completion on a request that never returned results.
//
// resultSources carries the ordered source metadata this specific call
// produced (search results, fetched pages) so terminal tinfoil-event
// markers can attribute sources to the exact search call that surfaced
// them. resultURLs is the same list in URL-only form kept for the
// Responses API `action.sources` shape.
type toolCallRecord struct {
	name            string
	arguments       map[string]any
	resultURLs      []string
	resultSources   []toolCallSource
	errorReason     string
	pii             *piiCheckResult
	piiBilling      serviceBilling
	promptInjection *promptInjectionResult
	fetchOutcomes   map[string]fetchURLOutcome
}

const (
	injectionErrorCodeUnavailable = "injection_check_unavailable"
	injectionErrorCodeBlocked     = "prompt_injection_blocked"
	injectionStatusPassed         = "passed"
	injectionStatusPartial        = "partial"
	injectionStatusBlocked        = "blocked"
	injectionStatusUnchecked      = "unchecked"
	injectionStatusUnavailable    = "unavailable"
	injectionStatusDisabled       = "disabled"
)

type promptInjectionResult struct {
	status    string
	hasCounts bool
	passed    int
	blocked   int
	unchecked int
}

type fetchURLOutcome struct {
	url             string
	status          string
	errorCode       string
	promptInjection *promptInjectionResult
}

func promptInjectionFromStructured(structured any) *promptInjectionResult {
	content, _ := structured.(map[string]any)
	raw, _ := content["prompt_injection"].(map[string]any)
	if raw == nil {
		return nil
	}
	status := strings.TrimSpace(stringValue(raw["status"]))
	if status == "" {
		return nil
	}
	result := &promptInjectionResult{status: status}
	passed, hasPassed := intValue(raw["passed"])
	blocked, hasBlocked := intValue(raw["blocked"])
	unchecked, hasUnchecked := intValue(raw["unchecked"])
	if hasPassed || hasBlocked || hasUnchecked {
		result.hasCounts = true
		result.passed = passed
		result.blocked = blocked
		result.unchecked = unchecked
	}
	return result
}

func structuredErrorCode(structured any) string {
	content, _ := structured.(map[string]any)
	return strings.TrimSpace(stringValue(content["error_code"]))
}

func fetchURLOutcomesFromStructured(structured any) map[string]fetchURLOutcome {
	content, _ := structured.(map[string]any)
	rawResults, _ := content["results"].([]any)
	if len(rawResults) == 0 {
		return nil
	}
	outcomes := make(map[string]fetchURLOutcome, len(rawResults))
	for _, raw := range rawResults {
		entry, _ := raw.(map[string]any)
		if entry == nil {
			continue
		}
		u := strings.TrimSpace(stringValue(entry["url"]))
		if u == "" {
			continue
		}
		status := strings.TrimSpace(stringValue(entry["status"]))
		if status != "completed" {
			status = "failed"
		}
		check := strings.TrimSpace(stringValue(entry["injection_check"]))
		outcome := fetchURLOutcome{
			url:    u,
			status: status,
		}
		if check != "" {
			outcome.promptInjection = &promptInjectionResult{status: check}
		}
		if status == "failed" {
			if check == injectionStatusBlocked {
				outcome.errorCode = injectionErrorCodeBlocked
			} else {
				outcome.errorCode = publicToolErrorReasonString
			}
		}
		outcomes[u] = outcome
	}
	if len(outcomes) == 0 {
		return nil
	}
	return outcomes
}

func encodePromptInjectionResult(pi *promptInjectionResult) map[string]any {
	if pi == nil || pi.status == "" {
		return nil
	}
	encoded := map[string]any{"status": pi.status}
	if pi.hasCounts {
		encoded["passed"] = pi.passed
		encoded["blocked"] = pi.blocked
		encoded["unchecked"] = pi.unchecked
	}
	return encoded
}

func publicToolFailureMetadata(toolName string, structured any, err error) (string, *promptInjectionResult) {
	if err == nil {
		return "", nil
	}
	if structuredErrorCode(structured) == injectionErrorCodeUnavailable {
		debugLogf("toolruntime: %s tool call failed closed: %v", toolName, err)
		return injectionErrorCodeUnavailable, &promptInjectionResult{status: injectionStatusUnavailable}
	}
	return publicToolErrorReason(toolName, err), nil
}

// piiCheckResult mirrors the PII metadata the websearch server attaches to
// a successful `search` result. It is only populated when the server
// reports that the check ran, so nil means "no PII signal for this call".
type piiCheckResult struct {
	masked        bool
	redactedQuery string
	redactions    []piiRedaction
}

// piiRedaction identifies a span the websearch server removed from the
// query, as a category plus zero-based Unicode code point offsets into the
// original query (end exclusive). The removed text itself is never sent.
type piiRedaction struct {
	kind  string
	start int
	end   int
}

// piiCheckResultFromStructured reads the websearch server's PII metadata
// off a `search` tool's structured content. Returns nil when the check did
// not run (or the server predates the fields) so callers can omit the
// signal entirely instead of guessing.
func piiCheckResultFromStructured(name string, structured any) *piiCheckResult {
	if !isRouterSearchToolName(name) {
		return nil
	}
	content, _ := structured.(map[string]any)
	checked, _ := content["pii_checked"].(bool)
	if !checked {
		return nil
	}
	result := &piiCheckResult{
		redactedQuery: stringValue(content["redacted_query"]),
	}
	result.masked, _ = content["pii_masked"].(bool)
	rawRedactions, _ := content["pii_redactions"].([]any)
	for _, raw := range rawRedactions {
		span, _ := raw.(map[string]any)
		start, startOK := intValue(span["start"])
		end, endOK := intValue(span["end"])
		if !startOK || !endOK {
			continue
		}
		result.redactions = append(result.redactions, piiRedaction{
			kind:  stringValue(span["type"]),
			start: start,
			end:   end,
		})
	}
	return result
}

// encodePIICheckResult renders the PII metadata in the shape carried on
// the `_tinfoil` sidecar and the tinfoil-event marker payload.
func encodePIICheckResult(pii *piiCheckResult) map[string]any {
	if pii == nil {
		return nil
	}
	redactions := make([]map[string]any, 0, len(pii.redactions))
	for _, span := range pii.redactions {
		redactions = append(redactions, map[string]any{
			"type":  span.kind,
			"start": span.start,
			"end":   span.end,
		})
	}
	return map[string]any{
		"masked":         pii.masked,
		"redacted_query": pii.redactedQuery,
		"redactions":     redactions,
	}
}

// toolCallSource is a single search result produced by a router tool
// call (a search hit or a fetched page). Titles are best-effort: a
// missing or empty title is surfaced as an empty string so clients can
// fall back to displaying the bare URL.
type toolCallSource struct {
	url           string
	title         string
	snippet       string
	publishedDate string
	author        string
}

// publicToolErrorReason returns a short, opaque status string safe to
// ship to clients via `web_search_call.reason`. Tool-side error text is
// never forwarded; every failure collapses onto the same code.
const publicToolErrorReasonString = "tool_error"

func publicToolErrorReason(toolName string, err error) string {
	if err == nil {
		return ""
	}
	debugLogf("toolruntime: %s tool call failed: %v", toolName, err)
	return publicToolErrorReasonString
}

// toolOutputSourcesToToolCallSources converts citations.ToolOutputSource
// to the toolCallSource type used by the events/progress system.
func toolOutputSourcesToToolCallSources(sources []citations.ToolOutputSource) []toolCallSource {
	if len(sources) == 0 {
		return nil
	}
	result := make([]toolCallSource, len(sources))
	for i, s := range sources {
		result[i] = toolCallSource{url: s.URL, title: s.Title}
	}
	return result
}

func structuredSearchToolCallSources(name string, structured any) []toolCallSource {
	if !isRouterSearchToolName(name) {
		return nil
	}
	content, _ := structured.(map[string]any)
	results, _ := content["results"].([]any)
	if len(results) == 0 {
		return nil
	}

	sources := make([]toolCallSource, 0, len(results))
	seen := make(map[string]struct{}, len(results))
	for _, rawResult := range results {
		result, _ := rawResult.(map[string]any)
		url := strings.TrimSpace(stringValue(result["url"]))
		if url == "" {
			continue
		}
		if _, duplicate := seen[url]; duplicate {
			continue
		}
		seen[url] = struct{}{}
		sources = append(sources, toolCallSource{
			url:           url,
			title:         strings.TrimSpace(stringValue(result["title"])),
			snippet:       stringValue(result["content"]),
			publishedDate: strings.TrimSpace(stringValue(result["published_date"])),
			author:        strings.TrimSpace(stringValue(result["author"])),
		})
	}
	if len(sources) == 0 {
		return nil
	}
	return sources
}

func toolCallSourcesForResult(name string, structured any, output string) []toolCallSource {
	if sources := structuredSearchToolCallSources(name, structured); len(sources) > 0 {
		return sources
	}
	if sources := structuredFetchToolCallSources(name, structured); len(sources) > 0 {
		return sources
	}
	return toolOutputSourcesToToolCallSources(citations.ExtractToolOutputSources(output))
}

func toolCallSourceURLs(sources []toolCallSource) []string {
	if len(sources) == 0 {
		return nil
	}
	urls := make([]string, 0, len(sources))
	for _, source := range sources {
		if source.url != "" {
			urls = append(urls, source.url)
		}
	}
	if len(urls) == 0 {
		return nil
	}
	return urls
}

// statusForRecord maps a recorded router tool call to the web_search_call
// status surfaced to clients.
func statusForRecord(record toolCallRecord) string {
	if record.errorReason == "" {
		return "completed"
	}
	return "failed"
}

// fetchArgumentURLs extracts the string URLs the model handed the fetch tool.
func fetchArgumentURLs(arguments map[string]any) []string {
	raw, ok := arguments["urls"].([]any)
	if !ok {
		return nil
	}
	urls := make([]string, 0, len(raw))
	for _, item := range raw {
		if url := strings.TrimSpace(stringValue(item)); url != "" {
			urls = append(urls, url)
		}
	}
	return urls
}

// ---------------------------------------------------------------------------
// Tinfoil-event header parsing
// ---------------------------------------------------------------------------

// tinfoilEventFlags tracks which opt-in marker families the caller
// requested via the `X-Tinfoil-Events` header. Each field gates the
// corresponding marker type so a client that only understands web
// search markers does not see unrelated markers.
type tinfoilEventFlags struct {
	webSearch bool
}

// parseTinfoilEventFlags parses the `X-Tinfoil-Events` header into per-family
// booleans. The header value is a comma-separated list of families the
// client is prepared to parse. We match case-insensitively and tolerate
// whitespace. A missing or empty header means the client gets a pristine
// spec-conformant stream with no markers at all.
func parseTinfoilEventFlags(h http.Header) tinfoilEventFlags {
	if h == nil {
		return tinfoilEventFlags{}
	}
	raw := h.Get(tinfoilEventsHeader)
	if raw == "" {
		return tinfoilEventFlags{}
	}
	var flags tinfoilEventFlags
	for _, part := range strings.Split(raw, ",") {
		family := strings.TrimSpace(part)
		if strings.EqualFold(family, tinfoilEventsWebSearch) {
			flags.webSearch = true
		}
	}
	return flags
}

// tinfoilEventsEnabled reports whether the caller opted into web-search
// tinfoil-event markers. Retained for call sites that only need the
// web-search gate.
func tinfoilEventsEnabled(h http.Header) bool {
	return parseTinfoilEventFlags(h).webSearch
}

// ---------------------------------------------------------------------------
// Tinfoil-event markers (Chat API text-stream markers)
// ---------------------------------------------------------------------------

// tinfoilEventMarker renders a single progress event as a text marker:
// a JSON payload wrapped in `<tinfoil-event>...</tinfoil-event>` tags
// padded with `\n` on both sides. The pad is part of the strip-regex
// contract used by the tinfoil-events parsers in the webapp and iOS
// apps and must not be changed without co-updating those parsers.
//
// When sources is non-empty the marker payload gains a top-level
// `sources` array of `{url, title}` objects so clients can attribute
// the citations produced by this specific tool call (e.g. one search
// among several in a multi-step turn) rather than having to merge all
// sources into one bucket per turn. Older clients ignore unknown keys.
//
// When pii is non-nil the payload gains a `pii` object describing the
// websearch server's masking of the query for this call (see
// piiCheckResult). It is only present on terminal search markers.
func tinfoilEventMarker(id, status string, action map[string]any, reason string, sources []toolCallSource, pii *piiCheckResult, promptInjection *promptInjectionResult) string {
	payload := map[string]any{
		"type":    tinfoilEventPayloadType,
		"item_id": id,
		"status":  status,
		"action":  action,
	}
	if reason != "" {
		payload["error"] = map[string]any{"code": reason}
	}
	if encoded := encodeMarkerSources(sources); len(encoded) > 0 {
		payload["sources"] = encoded
	}
	if encoded := encodePIICheckResult(pii); encoded != nil {
		payload["pii"] = encoded
	}
	if encoded := encodePromptInjectionResult(promptInjection); encoded != nil {
		payload["prompt_injection"] = encoded
	}
	data, err := json.Marshal(payload)
	if err != nil {
		// json.Marshal on a map with string keys and primitive /
		// map[string]any values cannot fail in practice. Fall back to
		// an empty payload rather than panicking so a bug here can
		// never break the main stream for a client.
		data = []byte(`{"type":"` + tinfoilEventPayloadType + `"}`)
	}
	return "\n" + tinfoilEventOpenTag + string(data) + tinfoilEventCloseTag + "\n"
}

// encodeMarkerSources maps toolCallSource into the plain-map shape used
// on the wire. Entries with an empty URL are dropped because a source
// without a target is not usable by a client. Titles are kept as-is,
// including empty strings, so clients can choose to fall back to the
// hostname rather than guess.
func encodeMarkerSources(sources []toolCallSource) []map[string]any {
	if len(sources) == 0 {
		return nil
	}
	encoded := make([]map[string]any, 0, len(sources))
	for _, source := range sources {
		if source.url == "" {
			continue
		}
		entry := map[string]any{
			"url":   source.url,
			"title": source.title,
		}
		if source.snippet != "" {
			// Full source text is forwarded as returned by the tool. If history
			// budget becomes a concern, model summarization is the likely lever.
			entry["snippet"] = source.snippet
		}
		encoded = append(encoded, entry)
	}
	if len(encoded) == 0 {
		return nil
	}
	return encoded
}

// tinfoilEventMarkersForRecords renders a sequence of in_progress then
// terminal markers (completed / failed) for the non-streaming paths,
// which only see recorded tool calls after they have already run. Each
// recorded `search` call yields one marker pair; each recorded `fetch`
// call yields one marker pair per URL so clients see the same
// progression as the streaming paths.
func tinfoilEventMarkersForRecords(records []toolCallRecord) string {
	if len(records) == 0 {
		return ""
	}
	var builder strings.Builder
	status := func(record toolCallRecord) string { return statusForRecord(record) }
	writePair := func(action map[string]any, s, reason string, sources []toolCallSource, pii *piiCheckResult, promptInjection *promptInjectionResult) {
		id := "ws_" + uuid.NewString()
		builder.WriteString(tinfoilEventMarker(id, "in_progress", action, "", nil, nil, nil))
		builder.WriteString(tinfoilEventMarker(id, s, action, reason, sources, pii, promptInjection))
	}
	for _, record := range records {
		switch {
		case isRouterSearchToolName(record.name):
			action := map[string]any{"type": "search"}
			if query := stringValue(record.arguments["query"]); query != "" {
				action["query"] = query
			}
			writePair(action, status(record), record.errorReason, record.resultSources, record.pii, record.promptInjection)
		case isRouterFetchToolName(record.name):
			urls := fetchArgumentURLs(record.arguments)
			if len(urls) == 0 {
				continue
			}
			for _, url := range urls {
				action := map[string]any{"type": "open_page", "url": url}
				urlStatus, urlReason, urlPI := fetchURLRecordState(record, url)
				var urlSources []toolCallSource
				if urlStatus == "completed" {
					urlSources = sourcesForURL(record.resultSources, url)
				}
				writePair(action, urlStatus, urlReason, urlSources, nil, urlPI)
			}
		}
	}
	return builder.String()
}

func fetchURLRecordState(record toolCallRecord, url string) (status, reason string, pi *promptInjectionResult) {
	if record.errorReason != "" {
		return "failed", record.errorReason, record.promptInjection
	}
	if outcome, ok := record.fetchOutcomes[url]; ok {
		return outcome.status, outcome.errorCode, outcome.promptInjection
	}
	return "completed", "", nil
}

// isWebSearchTool reports whether the named tool belongs to the web
// search family (search/router_search or fetch/router_fetch).
func isWebSearchTool(name string) bool {
	return isRouterSearchToolName(name) || isRouterFetchToolName(name)
}

// ---------------------------------------------------------------------------
// Web-search-call output items (Responses API)
// ---------------------------------------------------------------------------

// toActionSources wraps search results in the OpenAI-spec source shape and
// includes available Exa metadata as vendor extensions.
// Returns nil when the input is empty so callers can omit the field entirely.
func toActionSources(results []toolCallSource) []any {
	if len(results) == 0 {
		return nil
	}
	sources := make([]any, 0, len(results))
	for _, result := range results {
		if result.url == "" {
			continue
		}
		source := map[string]any{
			"type": "url",
			"url":  result.url,
		}
		if result.snippet != "" {
			source["snippet"] = result.snippet
		}
		if result.title != "" {
			source["title"] = result.title
		}
		if result.publishedDate != "" {
			source["published_date"] = result.publishedDate
		}
		if result.author != "" {
			source["author"] = result.author
		}
		sources = append(sources, source)
	}
	if len(sources) == 0 {
		return nil
	}
	return sources
}

// tinfoilSidecar builds the `_tinfoil` vendor-extension field that rides
// alongside a web_search_call item on the Responses API. Strict OpenAI
// SDKs ignore unknown object fields, so this is invisible to clients
// that don't opt into reading it; clients that do (tinfoil-webapp,
// tinfoil-ios, anyone building a richer error UI on top of Tinfoil) can
// consume it directly off `item._tinfoil` with no additional opt-in.
//
// The sidecar carries ONLY information the spec cannot express:
//   - `error.code`: an opaque router error code for clients that want
//     to branch UI on the specific reason. Present only when the tool
//     call errored.
//   - `pii`: the websearch server's PII masking report for a search
//     call: whether spans were masked, the sanitized query that was
//     actually searched, and the removed spans as offsets into the
//     original query. Present only when the server reports the check
//     ran, so its absence means "no signal", not "no PII".
//   - `prompt_injection`: the prompt-injection screening outcome for the
//     call. Present whenever the server reports one, so its absence means
//     the screening status is unknown.
//
// Returns nil when there is nothing worth surfacing (no error, PII
// report, or screening report) so the `_tinfoil` field is simply
// omitted from the item.
func tinfoilSidecar(errorCode string, pii *piiCheckResult, promptInjection *promptInjectionResult) map[string]any {
	if errorCode == "" && pii == nil && promptInjection == nil {
		return nil
	}
	sidecar := map[string]any{}
	if errorCode != "" {
		sidecar["error"] = map[string]any{"code": errorCode}
	}
	if encoded := encodePIICheckResult(pii); encoded != nil {
		sidecar["pii"] = encoded
	}
	if encoded := encodePromptInjectionResult(promptInjection); encoded != nil {
		sidecar["prompt_injection"] = encoded
	}
	return sidecar
}

// webSearchCallEvent builds a single web_search_call output item for the
// non-streaming `output[]` array. Anything the spec has no slot for
// (error codes, PII masking) rides on the `_tinfoil` sidecar.
func webSearchCallEvent(id, status, errorCode string, action map[string]any, pii *piiCheckResult, promptInjection *promptInjectionResult) map[string]any {
	item := map[string]any{
		"type":   "web_search_call",
		"id":     id,
		"status": status,
		"action": action,
	}
	if sidecar := tinfoilSidecar(errorCode, pii, promptInjection); sidecar != nil {
		item["_tinfoil"] = sidecar
	}
	return item
}

// buildWebSearchCallOutputItems turns recorded router tool calls into the
// web_search_call output items documented by OpenAI's Responses API.
//   - search tool calls become one action.type:"search" event with the query
//     and (when the caller opted in via `include:
//     ["web_search_call.action.sources"]`) the resolved source URLs and
//     snippets in the action's sources list.
//   - fetch tool calls become one action.type:"open_page" event per URL so
//     clients can correlate each fetched page with its surrounding search.
func buildWebSearchCallOutputItems(records []toolCallRecord, includeActionSources bool) []any {
	events := make([]any, 0, len(records))
	for _, record := range records {
		status := statusForRecord(record)
		switch {
		case isRouterSearchToolName(record.name):
			action := map[string]any{"type": "search"}
			if query := stringValue(record.arguments["query"]); query != "" {
				action["query"] = query
			}
			if includeActionSources {
				resultSources := record.resultSources
				if len(resultSources) == 0 {
					resultSources = make([]toolCallSource, 0, len(record.resultURLs))
					for _, url := range record.resultURLs {
						resultSources = append(resultSources, toolCallSource{url: url})
					}
				}
				if sources := toActionSources(resultSources); len(sources) > 0 {
					action["sources"] = sources
				}
			}
			events = append(events, webSearchCallEvent("ws_"+uuid.NewString(), status, record.errorReason, action, record.pii, record.promptInjection))
		case isRouterFetchToolName(record.name):
			for _, url := range fetchArgumentURLs(record.arguments) {
				action := map[string]any{"type": "open_page", "url": url}
				urlStatus, urlReason, urlPI := fetchURLRecordState(record, url)
				events = append(events, webSearchCallEvent("ws_"+uuid.NewString(), urlStatus, urlReason, action, nil, urlPI))
			}
		}
	}
	return events
}

// routerSynthesizedResponseItemTypes are the Responses output-item types the
// router builds itself rather than receiving from the upstream model. Keep
// this in sync with the builders above: adding a synthesized type means
// adding its builder and its entry here, so stripClientSyntheticResponseItems
// drops the echoed-back variant on the input side too.
var routerSynthesizedResponseItemTypes = map[string]struct{}{
	"web_search_call": {},
}

// stripClientSyntheticResponseItems drops router-synthesized output items
// (see routerSynthesizedResponseItemTypes) that clients echo back as input;
// the upstream model never produced them and rejects them. Input-side
// counterpart to the output-side builders above.
func stripClientSyntheticResponseItems(input any) any {
	items, ok := input.([]any)
	if !ok {
		return input
	}
	filtered := make([]any, 0, len(items))
	for _, raw := range items {
		if item, ok := raw.(map[string]any); ok {
			if _, drop := routerSynthesizedResponseItemTypes[stringValue(item["type"])]; drop {
				continue
			}
		}
		filtered = append(filtered, raw)
	}
	return filtered
}

// ---------------------------------------------------------------------------
// Attach output (non-streaming finalize)
// ---------------------------------------------------------------------------

// attachChatOutput walks each choice once, normalizes citation links,
// computes url_citation annotations, and prepends any enabled tinfoil-event
// marker families. Adding a new marker type is one if-block in the prefix
// builder; the choice iteration and annotation shift happen exactly once.
func attachChatOutput(body map[string]any, state *citations.State, toolCalls *toolCallLog, eventFlags tinfoilEventFlags) {
	if body == nil || state == nil {
		return
	}
	records := toolCalls.list()
	choices, _ := body["choices"].([]any)
	for _, rawChoice := range choices {
		choice, _ := rawChoice.(map[string]any)
		if choice == nil {
			continue
		}
		message, _ := choice["message"].(map[string]any)
		if message == nil {
			continue
		}
		content := stringValue(message["content"])
		content = state.ResolveHarmonyCitations(content)
		content = citations.NormalizeLinks(content)
		annotations := state.NestedAnnotationsFor(content)

		// --- marker prefix: one block per tool type ---
		var prefix string
		if eventFlags.webSearch {
			prefix += tinfoilEventMarkersForRecords(records)
		}

		if prefix != "" {
			content = prefix + content
			citations.ShiftNestedAnnotationIndices(annotations, utf8.RuneCountInString(prefix))
		}
		message["content"] = content
		if len(annotations) > 0 {
			message["annotations"] = annotations
		}
	}
}

// attachResponsesOutput walks output items once, normalizes citation links,
// computes flat url_citation annotations, and prepends tool-call output
// items for every recorded router-owned call. Adding a new output-item type
// is one call to its builder; the annotation walk and the prepend happen
// exactly once.
func attachResponsesOutput(body map[string]any, state *citations.State, toolCalls *toolCallLog, includeActionSources bool) {
	if body == nil || state == nil {
		return
	}
	outputItems, _ := body["output"].([]any)
	for _, rawItem := range outputItems {
		item, _ := rawItem.(map[string]any)
		if item == nil || stringValue(item["type"]) != "message" {
			continue
		}
		contentList, _ := item["content"].([]any)
		for _, rawContent := range contentList {
			contentMap, _ := rawContent.(map[string]any)
			if contentMap == nil || stringValue(contentMap["type"]) != "output_text" {
				continue
			}
			text := stringValue(contentMap["text"])
			text = state.ResolveHarmonyCitations(text)
			text = citations.NormalizeLinks(text)
			contentMap["text"] = text
			annotations := state.FlatAnnotationsFor(text)
			if len(annotations) > 0 {
				contentMap["annotations"] = annotations
			}
		}
	}

	records := toolCalls.list()
	if len(records) == 0 {
		return
	}

	// --- output items: one builder per tool type ---
	wsEvents := buildWebSearchCallOutputItems(records, includeActionSources)

	if len(wsEvents) == 0 {
		return
	}
	prepended := make([]any, 0, len(wsEvents)+len(outputItems))
	prepended = append(prepended, wsEvents...)
	prepended = append(prepended, outputItems...)
	body["output"] = prepended
}
