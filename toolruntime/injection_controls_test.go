package toolruntime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tinfoilsh/confidential-model-router/toolcontext"
	"github.com/tinfoilsh/confidential-model-router/toolruntime/citations"
)

func TestToolSessionHeaders_SendEachCheckOnOrOff(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	for _, tc := range []struct {
		name           string
		checks         string
		pii, injection string
	}{
		{"both checks run when the caller says nothing", ``, "true", "true"},
		{"enabled false turns each check off", `, "pii_check_options": {"enabled": false}, "prompt_injection_check_options": {"enabled": false}`, "false", "false"},
		{"a block that is not an object keeps its check on", `, "pii_check_options": true, "prompt_injection_check_options": true`, "true", "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := unmarshal(t, `{"model": "gpt-oss-120b", "tools": [{"type": "web_search"}]`+tc.checks+`}`)
			routerOpts, err := ExtractRouterOptions(body)
			if err != nil {
				t.Fatalf("ExtractRouterOptions: %v", err)
			}
			headers, _ := toolSessionHeaders(req, "req-1", "gpt-oss-120b", body, parseSafetyOptIns(routerOpts, body))
			if got := headers.Get(toolcontext.HeaderPIICheck); got != tc.pii {
				t.Fatalf("%s = %q, want %q", toolcontext.HeaderPIICheck, got, tc.pii)
			}
			if got := headers.Get(toolcontext.HeaderInjectionCheck); got != tc.injection {
				t.Fatalf("%s = %q, want %q", toolcontext.HeaderInjectionCheck, got, tc.injection)
			}
			if screens := parseResponsesWebSearchOptions(routerOpts, body).screensInjection(); screens != (tc.injection == "true") {
				t.Fatalf("screensInjection = %v, want %v", screens, tc.injection == "true")
			}
		})
	}

	headers, _ := toolSessionHeaders(req, "req-1", "gpt-oss-120b", map[string]any{}, safetyOptIns{})
	if headers.Get(toolcontext.HeaderPIICheck) != "true" || headers.Get(toolcontext.HeaderInjectionCheck) != "true" {
		t.Fatalf("unset safety opt-ins turned a check off: %v", headers)
	}
}

func TestMaxFetchCharsIsTheCallersToSet(t *testing.T) {
	body := unmarshal(t, `{
		"model": "gpt-oss-120b",
		"tools": [{"type": "web_search", "max_fetch_chars": 120000}]
	}`)
	routerOpts, err := ExtractRouterOptions(body)
	if err != nil {
		t.Fatalf("ExtractRouterOptions: %v", err)
	}

	wsOpts := parseResponsesWebSearchOptions(routerOpts, body)
	args := map[string]any{"urls": []any{"https://example.com"}, "max_content_chars": 999999}
	wsOpts.applyToFetchArgs(args)
	if args["max_content_chars"] != 120000 {
		t.Fatalf("max_content_chars = %v, want 120000", args["max_content_chars"])
	}

	unlimitedBody := unmarshal(t, `{
		"model": "gpt-oss-120b",
		"web_search_options": {"max_fetch_chars": -1}
	}`)
	unlimitedRouterOpts, err := ExtractRouterOptions(unlimitedBody)
	if err != nil {
		t.Fatalf("ExtractRouterOptions(-1): %v", err)
	}
	unlimitedOpts := parseChatWebSearchOptions(unlimitedRouterOpts, unlimitedBody)
	unlimitedArgs := map[string]any{"urls": []any{"https://example.com"}}
	unlimitedOpts.applyToFetchArgs(unlimitedArgs)
	if unlimitedArgs["max_content_chars"] != -1 {
		t.Fatalf("max_content_chars = %v, want -1", unlimitedArgs["max_content_chars"])
	}

	modelArgs := map[string]any{"urls": []any{"https://example.com"}, "max_content_chars": -1}
	webSearchOptions{}.applyToFetchArgs(modelArgs)
	if _, set := modelArgs["max_content_chars"]; set {
		t.Fatalf("the model chose the page length without the caller: %v", modelArgs)
	}
}

func connectStubMCPRegistry(t *testing.T, searchHandler, fetchHandler func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error)) *sessionRegistry {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "websearch-test", Version: "1"}, nil)
	if searchHandler != nil {
		server.AddTool(&mcp.Tool{
			Name:        "search",
			Description: "search",
			InputSchema: map[string]any{"type": "object"},
		}, searchHandler)
	}
	if fetchHandler != nil {
		server.AddTool(&mcp.Tool{
			Name:        "fetch",
			Description: "fetch",
			InputSchema: map[string]any{"type": "object"},
		}, fetchHandler)
	}
	cTransport, sTransport := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := server.Connect(ctx, sTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	cs, err := client.Connect(ctx, cTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	listErr := func(reg *sessionRegistry, err error) *sessionRegistry {
		if err != nil {
			t.Fatalf("buildSessionRegistry: %v", err)
		}
		t.Cleanup(reg.CloseAll)
		return reg
	}
	return listErr(buildSessionRegistry(ctx, []Profile{WebSearch}, nil, dialFromMap(map[string]*mcp.ClientSession{WebSearch.Name: cs})))
}

func TestPerURLFetchOutcomes_StreamingAndNonStreamingParity(t *testing.T) {
	const cleanURL = "https://example.com/clean"
	const blockedURL = "https://example.com/blocked"
	const failedURL = "https://example.com/missing"

	reg := connectStubMCPRegistry(t, nil, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			StructuredContent: map[string]any{
				"pages": []any{
					map[string]any{"url": cleanURL, "content": "Clean text", "injection_check": "passed"},
				},
				"results": []any{
					map[string]any{"url": cleanURL, "status": "completed", "content": "Clean text", "injection_check": "passed"},
					map[string]any{"url": blockedURL, "status": "failed", "error": "content blocked by safety filters", "injection_check": "blocked"},
					map[string]any{"url": failedURL, "status": "failed", "error": "upstream content fetch failed"},
				},
				"prompt_injection": map[string]any{"status": "passed", "passed": 1, "blocked": 1},
			},
		}, nil
	})

	call := toolCall{
		id:        "call_1",
		name:      routerFetchToolName,
		arguments: map[string]any{"urls": []any{cleanURL, blockedURL, failedURL}},
	}

	// Non-streaming path
	log := &toolCallLog{}
	executeRouterToolCall(context.Background(), reg, call, webSearchOptions{}, nil, &citations.State{}, log, "", "")
	items := buildWebSearchCallOutputItems(log.list(), false)
	if len(items) != 3 {
		t.Fatalf("expected 3 open_page output items, got %d", len(items))
	}
	byURL := map[string]map[string]any{}
	for _, raw := range items {
		item := raw.(map[string]any)
		action := item["action"].(map[string]any)
		byURL[action["url"].(string)] = item
	}
	if byURL[cleanURL]["status"] != "completed" {
		t.Fatalf("clean URL status = %v, want completed", byURL[cleanURL]["status"])
	}
	cleanPI := byURL[cleanURL]["_tinfoil"].(map[string]any)["prompt_injection"].(map[string]any)
	if cleanPI["status"] != "passed" {
		t.Fatalf("clean URL prompt_injection = %v, want passed", cleanPI)
	}
	if byURL[blockedURL]["status"] != "failed" {
		t.Fatalf("blocked URL status = %v, want failed", byURL[blockedURL]["status"])
	}
	blockedSidecar := byURL[blockedURL]["_tinfoil"].(map[string]any)
	if blockedSidecar["error"].(map[string]any)["code"] != injectionErrorCodeBlocked {
		t.Fatalf("blocked URL error = %v", blockedSidecar["error"])
	}
	if blockedSidecar["prompt_injection"].(map[string]any)["status"] != "blocked" {
		t.Fatalf("blocked URL prompt_injection = %v", blockedSidecar["prompt_injection"])
	}
	if byURL[failedURL]["status"] != "failed" {
		t.Fatalf("failed URL status = %v, want failed", byURL[failedURL]["status"])
	}
	if _, hasPI := byURL[failedURL]["_tinfoil"].(map[string]any)["prompt_injection"]; hasPI {
		t.Fatalf("pre-check network failure should not claim prompt_injection status: %v", byURL[failedURL]["_tinfoil"])
	}

	// Streaming Responses path
	streamer, rec := newTestResponsesStreamerForSpecEvents(t)
	_, err := streamer.executeTool(context.Background(), reg, call, false)
	if err != nil {
		t.Fatalf("streaming fetch error: %v", err)
	}
	doneByURL := map[string]map[string]any{}
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: {") {
			continue
		}
		var env map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &env); err != nil {
			t.Fatal(err)
		}
		if env["type"] == "response.output_item.done" {
			item := env["item"].(map[string]any)
			url := item["action"].(map[string]any)["url"].(string)
			doneByURL[url] = item
		}
	}
	if doneByURL[cleanURL]["status"] != "completed" || doneByURL[blockedURL]["status"] != "failed" || doneByURL[failedURL]["status"] != "failed" {
		t.Fatalf("streaming per-URL statuses mismatch: %+v", doneByURL)
	}
}

func TestScreening_FailsClosedOnMissingMetadataAndSurfacesUnavailable(t *testing.T) {
	opts := webSearchOptions{}

	for name, promptInjection := range map[string]any{
		"missing prompt_injection metadata from older server fails closed": nil,
		"an unrecognized screening status fails closed":                    map[string]any{"status": "failed", "passed": 1},
	} {
		t.Run(name, func(t *testing.T) {
			structured := map[string]any{
				"results": []any{map[string]any{"title": "Secret", "url": "https://a.test", "content": "unchecked-payload"}},
			}
			if promptInjection != nil {
				structured["prompt_injection"] = promptInjection
			}
			reg := connectStubMCPRegistry(t, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{StructuredContent: structured}, nil
			}, nil)

			log := &toolCallLog{}
			output := executeRouterToolCall(
				context.Background(),
				reg,
				toolCall{id: "c1", name: routerSearchToolName, arguments: map[string]any{"query": "q"}},
				opts,
				nil,
				&citations.State{},
				log,
				"", "",
			)
			if strings.Contains(output, "unchecked-payload") {
				t.Fatalf("fail-closed leaked unchecked payload to model: %q", output)
			}
			items := buildWebSearchCallOutputItems(log.list(), false)
			item := items[0].(map[string]any)
			if item["status"] != "failed" {
				t.Fatalf("status = %v, want failed", item["status"])
			}
			sidecar := item["_tinfoil"].(map[string]any)
			if sidecar["error"].(map[string]any)["code"] != injectionErrorCodeUnavailable {
				t.Fatalf("error code = %v, want %q", sidecar["error"], injectionErrorCodeUnavailable)
			}
			if sidecar["prompt_injection"].(map[string]any)["status"] != "unavailable" {
				t.Fatalf("prompt_injection = %v, want unavailable", sidecar["prompt_injection"])
			}
		})
	}

	t.Run("structured error_code from websearch surfaces unavailable", func(t *testing.T) {
		reg := connectStubMCPRegistry(t, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				IsError: true,
				Content: []mcp.Content{&mcp.TextContent{Text: "prompt injection check unavailable"}},
				StructuredContent: map[string]any{
					"error_code":          injectionErrorCodeUnavailable,
					"pii_filter_requests": 1,
				},
			}, nil
		}, nil)

		log := &toolCallLog{}
		executeRouterToolCall(
			context.Background(),
			reg,
			toolCall{id: "c1", name: routerSearchToolName, arguments: map[string]any{"query": "q"}},
			opts,
			nil,
			&citations.State{},
			log,
			"", "",
		)
		if got := log.piiFilterCalls(); got != 1 {
			t.Fatalf("piiFilterCalls = %d, want 1", got)
		}
		items := buildWebSearchCallOutputItems(log.list(), false)
		sidecar := items[0].(map[string]any)["_tinfoil"].(map[string]any)
		if sidecar["error"].(map[string]any)["code"] != injectionErrorCodeUnavailable {
			t.Fatalf("error code = %v, want %q", sidecar["error"], injectionErrorCodeUnavailable)
		}
		if sidecar["prompt_injection"].(map[string]any)["status"] != "unavailable" {
			t.Fatalf("prompt_injection = %v, want unavailable", sidecar["prompt_injection"])
		}
	})

	t.Run("screening turned off passes results through without metadata", func(t *testing.T) {
		reg := connectStubMCPRegistry(t, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{StructuredContent: map[string]any{
				"results": []any{map[string]any{"title": "Page", "url": "https://a.test", "content": "page-content"}},
			}}, nil
		}, nil)
		output := executeRouterToolCall(
			context.Background(),
			reg,
			toolCall{id: "c1", name: routerSearchToolName, arguments: map[string]any{"query": "q"}},
			webSearchOptions{injectionCheckOff: true},
			nil,
			&citations.State{},
			&toolCallLog{},
			"", "",
		)
		if !strings.Contains(output, "page-content") {
			t.Fatalf("a search with screening off was withheld: %q", output)
		}
	})

	t.Run("structured PII error_code from websearch surfaces pii_check_unavailable", func(t *testing.T) {
		reg := connectStubMCPRegistry(t, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				IsError:           true,
				Content:           []mcp.Content{&mcp.TextContent{Text: "PII check unavailable"}},
				StructuredContent: map[string]any{"error_code": piiErrorCodeUnavailable, "pii_filter_requests": 1},
			}, nil
		}, nil)
		log := &toolCallLog{}
		executeRouterToolCall(
			context.Background(),
			reg,
			toolCall{id: "c1", name: routerSearchToolName, arguments: map[string]any{"query": "q"}},
			opts,
			nil,
			&citations.State{},
			log,
			"", "",
		)
		items := buildWebSearchCallOutputItems(log.list(), false)
		item := items[0].(map[string]any)
		if item["status"] != "failed" || item["_tinfoil"].(map[string]any)["error"].(map[string]any)["code"] != piiErrorCodeUnavailable {
			t.Fatalf("item = %+v, want failed with %q", item, piiErrorCodeUnavailable)
		}
	})
}
