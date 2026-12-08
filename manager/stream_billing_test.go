package manager

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/tinfoilsh/confidential-model-router/billing"
)

type reportedMeter struct {
	Name     string `json:"name"`
	Quantity int64  `json:"quantity"`
}

type reportedEvent struct {
	CustomerRequests int64             `json:"customer_requests"`
	Meters           []reportedMeter   `json:"meters"`
	Attributes       map[string]string `json:"attributes"`
}

// streamBillingEvents proxies one streaming request to a backend that
// answers with status and stream, and returns the billing events reported.
func streamBillingEvents(t *testing.T, status int, stream string) []reportedEvent {
	t.Helper()
	var mu sync.Mutex
	var events []reportedEvent
	ingestion := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var delivery struct {
			Events []reportedEvent `json:"events"`
		}
		if err := json.NewDecoder(r.Body).Decode(&delivery); err != nil {
			t.Errorf("decode usage delivery: %v", err)
		}
		mu.Lock()
		events = append(events, delivery.Events...)
		mu.Unlock()
	}))
	defer ingestion.Close()
	collector := billing.NewCollector(ingestion.URL, "test-router", "test-secret")
	defer collector.Stop()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, stream)
	}))
	defer backend.Close()
	target, _ := url.Parse(backend.URL)
	proxy := newProxy(target.Host, "request-priced-model", nil, collector, newCircuitBreaker())
	proxy.Transport = http.DefaultTransport
	proxy.Director = func(req *http.Request) { req.URL.Scheme, req.URL.Host = target.Scheme, target.Host }

	req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", strings.NewReader("audio"))
	req.Header.Set("Authorization", "Bearer tk_customer")
	req.Header.Set("X-Tinfoil-Client-Requested-Usage", "true")
	recorder := httptest.NewRecorder()
	proxy.ServeHTTP(recorder, req)
	collector.Stop()

	if recorder.Code != status || recorder.Body.String() != stream {
		t.Fatalf("client received status %d and body %q, want %d and %q", recorder.Code, recorder.Body.String(), status, stream)
	}
	mu.Lock()
	defer mu.Unlock()
	return events
}

// A streamed answer is billed once whether or not the engine reports usage,
// so per-request models cannot be used for free by asking for a stream.
func TestProxyBillsStreamedResponseOnce(t *testing.T) {
	const transcript = "data: {\"type\":\"transcription.chunk\",\"text\":\"hello\"}\n\n"
	const usageChunk = "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3,\"total_tokens\":10}}\n\n"
	const done = "data: [DONE]\n\n"

	t.Run("without usage", func(t *testing.T) {
		events := streamBillingEvents(t, http.StatusOK, transcript+done)
		if len(events) != 1 {
			t.Fatalf("billing events = %+v, want exactly one", events)
		}
		event := events[0]
		want := []reportedMeter{{Name: "input_tokens"}, {Name: "output_tokens"}}
		if event.CustomerRequests != 1 || len(event.Meters) != len(want) || event.Meters[0] != want[0] || event.Meters[1] != want[1] {
			t.Fatalf("billing event = %+v, want one customer request with zero tokens", event)
		}
		if event.Attributes["streaming"] != "true" || event.Attributes["model"] != "request-priced-model" {
			t.Fatalf("billing event attributes = %v", event.Attributes)
		}
	})

	t.Run("with usage", func(t *testing.T) {
		events := streamBillingEvents(t, http.StatusOK, transcript+usageChunk+done)
		if len(events) != 1 {
			t.Fatalf("billing events = %+v, want exactly one", events)
		}
		event := events[0]
		want := []reportedMeter{{Name: "input_tokens", Quantity: 7}, {Name: "output_tokens", Quantity: 3}}
		if event.CustomerRequests != 1 || len(event.Meters) != len(want) || event.Meters[0] != want[0] || event.Meters[1] != want[1] {
			t.Fatalf("billing event = %+v, want one customer request with the reported usage", event)
		}
	})

	t.Run("failed stream", func(t *testing.T) {
		if events := streamBillingEvents(t, http.StatusServiceUnavailable, "data: {\"error\":\"overloaded\"}\n\n"); len(events) != 0 {
			t.Fatalf("billing events = %+v, want none for a failed stream", events)
		}
	})
}
