//go:build localharness

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tinfoilsh/confidential-model-router/manager"
	usagereporting "github.com/tinfoilsh/usage-reporting-go"
)

const usageContextTestKey = "tk_test"
const testClientRequestID = "3cde95a7-bd30-476e-a981-45ba6629dd82"

func TestClientRequestIDSurvivesStreamCancellation(t *testing.T) {
	const frame = `data: {"choices":[{"index":0,"delta":{"content":"partial"}}],"usage":{"prompt_tokens":9,"completion_tokens":2,"total_tokens":11}}`
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	reports := make(chan usagereporting.Batch, 1)
	em, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == usagereporting.IngestionPath {
			var batch usagereporting.Batch
			if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
				t.Error(err)
			}
			reports <- batch
			return
		}
		io.WriteString(w, `{"rate_limit":{"decision":"allowed","retry_after_seconds":0}}`)
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Request-Id", "engine-id")
		io.WriteString(w, frame+"\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-ctx.Done():
			t.Error("model request was not canceled")
		}
	}), "", false)
	defer manager.EnableBillingForTest(em)()
	server := httptest.NewServer(handler)
	defer server.Close()
	client, disconnect := context.WithCancel(ctx)
	defer disconnect()
	req, err := http.NewRequestWithContext(client, http.MethodPost, server.URL+"/v1/chat/completions", strings.NewReader(`{"model":"gpt-oss-120b","messages":[],"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+usageContextTestKey)
	req.Header.Set(manager.ClientRequestIDHeader, testClientRequestID)
	req.Header.Set(manager.UsageMetricsRequestHeader, "true")
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != frame {
		t.Fatalf("first frame: %q, %v", line, err)
	}
	disconnect()
	select {
	case batch := <-reports:
		if len(batch.Events) != 1 {
			t.Fatalf("got %d events", len(batch.Events))
		}
		event := batch.Events[0]
		if event.RequestID != "engine-id" || event.Attributes["client_request_id"] != testClientRequestID {
			t.Fatalf("request IDs: %q, %q", event.RequestID, event.Attributes["client_request_id"])
		}
		meters := map[string]int64{}
		for _, m := range event.Meters {
			meters[m.Name] = m.Quantity
		}
		if meters[usagereporting.MeterInputTokens] != 9 || meters[usagereporting.MeterOutputTokens] != 2 {
			t.Fatalf("partial usage: %v", meters)
		}
	case <-ctx.Done():
		t.Fatal("no usage report after disconnect")
	}
}

func TestRejectInvalidClientRequestID(t *testing.T) {
	unexpected := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected dispatch to %s", r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	})
	_, handler := newAdmissionHarness(t, unexpected, unexpected, "", false)
	for _, values := range [][]string{{""}, {"invalid"}, {"00000000-0000-0000-0000-000000000000"}, {testClientRequestID, testClientRequestID}} {
		req := admissionRequest("/v1/chat/completions", `{"model":"gpt-oss-120b","messages":[]}`, usageContextTestKey)
		for _, value := range values {
			req.Header.Add(manager.ClientRequestIDHeader, value)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), manager.ClientRequestIDHeader) {
			t.Errorf("%q: HTTP %d: %s", values, rec.Code, rec.Body.String())
		}
	}
}

// harnessUsageContext signs the usage context the chat harness attaches to
// each of a run's model calls.
func harnessUsageContext(t *testing.T, bill bool, secret string) http.Header {
	t.Helper()
	h := http.Header{}
	if err := usagereporting.SetHeaders(h, usagereporting.Context{
		ContextID:           "run-1",
		RootRequestID:       "run-1",
		ParentService:       "harness",
		APIKeyHash:          usagereporting.HashAPIKey(usageContextTestKey),
		Depth:               1,
		BillCustomerRequest: bill,
		IssuedAt:            time.Now(),
	}, secret); err != nil {
		t.Fatal(err)
	}
	return h
}

// TestUsageContextSetsCustomerRequests sends harness model calls through the
// real router, on the plain proxy and the tool loop, streamed and not, and
// checks the customer requests their single billing event carries.
func TestUsageContextSetsCustomerRequests(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "usage-tools", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "search"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "search result"}}}, nil, nil
	})
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true})

	for _, route := range []struct{ name, body string }{
		{"proxy", `{"model":"gpt-oss-120b","messages":[{"role":"user","content":"hi"}]}`},
		{"proxy streaming", `{"model":"gpt-oss-120b","messages":[{"role":"user","content":"hi"}],"stream":true}`},
		{"tool loop", `{"model":"gpt-oss-120b","messages":[{"role":"user","content":"hi"}],"web_search_options":{}}`},
		{"tool loop streaming", `{"model":"gpt-oss-120b","messages":[{"role":"user","content":"hi"}],"web_search_options":{},"stream":true}`},
	} {
		for _, tc := range []struct {
			name     string
			usage    func(t *testing.T, secret string) http.Header
			want     int64
			clientID string
			refused  bool
		}{
			{name: "no usage context", usage: func(*testing.T, string) http.Header { return nil }, want: 1, clientID: testClientRequestID},
			{name: "harness turn already billed", usage: func(t *testing.T, secret string) http.Header { return harnessUsageContext(t, false, secret) }, want: 0},
			{name: "harness turn billed", usage: func(t *testing.T, secret string) http.Header { return harnessUsageContext(t, true, secret) }, want: 1},
			{name: "forged usage context", usage: func(t *testing.T, _ string) http.Header { return harnessUsageContext(t, false, "forged-secret") }, refused: true},
		} {
			t.Run(route.name+"/"+tc.name, func(t *testing.T) {
				var admissions, models atomic.Int64
				var mu sync.Mutex
				var events []usagereporting.Event
				var toolHeaders http.Header
				em, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case routeContextPath:
						admissions.Add(1)
						io.WriteString(w, `{"rate_limit":{"decision":"allowed","retry_after_seconds":0}}`)
					case usagereporting.IngestionPath:
						var batch usagereporting.Batch
						if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
							t.Error(err)
						}
						mu.Lock()
						events = append(events, batch.Events...)
						mu.Unlock()
					default:
						t.Errorf("unexpected CP path %s", r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
				}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Values(manager.ClientRequestIDHeader) != nil {
						t.Error("client request ID forwarded upstream")
					}
					if r.URL.Path == "/mcp" {
						mu.Lock()
						toolHeaders = r.Header.Clone()
						mu.Unlock()
						mcpHandler.ServeHTTP(w, r)
						return
					}
					models.Add(1)
					var request map[string]any
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Error(err)
					}
					if request["stream"] == true {
						w.Header().Set("Content-Type", "text/event-stream")
						io.WriteString(w, `data: {"id":"up_1","created":1700000001,"model":"gpt-oss-120b","choices":[{"index":0,"delta":{"role":"assistant","content":"final answer"}}]}`+"\n\n")
						io.WriteString(w, `data: {"id":"up_1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`+"\n\n")
						io.WriteString(w, "data: [DONE]\n\n")
						return
					}
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, `{"id":"up_1","choices":[{"index":0,"message":{"role":"assistant","content":"final answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
				}), "", false)
				stopBilling := manager.EnableBillingForTest(em)

				r := admissionRequest("/v1/chat/completions", route.body, usageContextTestKey)
				if tc.clientID != "" {
					r.Header.Set(manager.ClientRequestIDHeader, strings.ToUpper(tc.clientID))
				}
				for key, values := range tc.usage(t, em.UsageContextSecret()) {
					r.Header[key] = values
				}
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, r)
				handler.client.refreshes.Wait()
				stopBilling()

				mu.Lock()
				defer mu.Unlock()
				if tc.refused {
					if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "usage context") {
						t.Fatalf("forged usage context: HTTP %d: %s", rec.Code, rec.Body.String())
					}
					if admissions.Load() != 0 || models.Load() != 0 || len(events) != 0 {
						t.Fatalf("forged usage context reached admission=%d models=%d billing=%d", admissions.Load(), models.Load(), len(events))
					}
					return
				}
				if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "final answer") {
					t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
				}
				if len(events) != 1 {
					t.Fatalf("billing events = %d, want 1: %+v", len(events), events)
				}
				event := events[0]
				id, present := event.Attributes["client_request_id"]
				if present != (tc.clientID != "") || id != tc.clientID {
					t.Errorf("client request ID: %q, present=%t", id, present)
				}
				if strings.Contains(route.body, "web_search_options") {
					usage, signed, err := usagereporting.FromHeaders(toolHeaders, em.UsageContextSecret(), time.Now(), time.Minute)
					if err != nil || !signed || !usagereporting.VerifyAPIKeyHash(usageContextTestKey, usage.APIKeyHash) {
						t.Fatalf("invalid tool usage context: signed=%t err=%v", signed, err)
					}
					wantRoot := usage.ContextID
					if present {
						wantRoot = "client:" + id
					}
					if usage.RootRequestID != wantRoot {
						t.Errorf("tool root = %q, want %q", usage.RootRequestID, wantRoot)
					}
				}
				if event.CustomerRequests != tc.want || event.APIKey != usageContextTestKey {
					t.Fatalf("customer requests = %d for %q, want %d", event.CustomerRequests, event.APIKey, tc.want)
				}
				if _, nested := event.Attributes["parent_service"]; nested {
					t.Fatalf("event marked nested, which the control plane never counts: %+v", event.Attributes)
				}
			})
		}
	}
}
