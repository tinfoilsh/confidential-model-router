package manager

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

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

// billedStreamProxy returns a proxy to backend whose billing events are
// collected, and a function that flushes and returns them.
func billedStreamProxy(t *testing.T, backend http.Handler) (*httputil.ReverseProxy, func() []reportedEvent) {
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
	t.Cleanup(ingestion.Close)
	collector := billing.NewCollector(ingestion.URL, "test-router", "test-secret")
	t.Cleanup(collector.Stop)

	server := httptest.NewServer(backend)
	t.Cleanup(server.Close)
	target, _ := url.Parse(server.URL)
	proxy := newProxy(target.Host, "request-priced-model", nil, collector, newCircuitBreaker())
	proxy.Transport = http.DefaultTransport
	proxy.Director = func(req *http.Request) { req.URL.Scheme, req.URL.Host = target.Scheme, target.Host }

	return proxy, func() []reportedEvent {
		collector.Stop()
		mu.Lock()
		defer mu.Unlock()
		return events
	}
}

// streamBillingEvents proxies one streaming request to a backend that
// answers with status and stream, and returns the billing events reported.
func streamBillingEvents(t *testing.T, status int, stream string) []reportedEvent {
	t.Helper()
	proxy, reported := billedStreamProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, stream)
	}))

	req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", strings.NewReader("audio"))
	req.Header.Set("Authorization", "Bearer tk_customer")
	req.Header.Set("X-Tinfoil-Client-Requested-Usage", "true")
	recorder := httptest.NewRecorder()
	proxy.ServeHTTP(recorder, req)

	if recorder.Code != status || recorder.Body.String() != stream {
		t.Fatalf("client received status %d and body %q, want %d and %q", recorder.Code, recorder.Body.String(), status, stream)
	}
	return reported()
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

	t.Run("stream that reports an error", func(t *testing.T) {
		if events := streamBillingEvents(t, http.StatusOK, transcript+"data: {\"error\":{\"message\":\"engine failed\"}}\n\n"+done); len(events) != 0 {
			t.Fatalf("billing events = %+v, want none for a stream that reports an error", events)
		}
	})
}

// A client that leaves part way through a stream has still been served, so
// the request is billed once even though the stream never finishes.
func TestProxyBillsStreamAbandonedByClient(t *testing.T) {
	const transcript = "data: {\"type\":\"transcription.chunk\",\"text\":\"hello\"}\n"
	proxy, reported := billedStreamProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, transcript+"\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	// The proxy returns only once the stream has reported its outcome,
	// because nothing else ends its read of an idle stream.
	served := make(chan struct{})
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(served)
		proxy.ServeHTTP(w, r)
	}))
	defer router.Close()

	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, router.URL+"/v1/audio/transcriptions", strings.NewReader("audio"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer tk_customer")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if line, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil || line != transcript {
		t.Fatalf("first stream line = %q, %v; want %q", line, err, transcript)
	}
	leave()
	select {
	case <-served:
	case <-time.After(2 * time.Second):
		t.Fatal("proxy did not finish after the client left")
	}

	events := reported()
	if len(events) != 1 {
		t.Fatalf("billing events = %+v, want exactly one", events)
	}
	if event := events[0]; event.CustomerRequests != 1 || event.Attributes["streaming"] != "true" {
		t.Fatalf("billing event = %+v, want one streamed customer request", event)
	}
}
