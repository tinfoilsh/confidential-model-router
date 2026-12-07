package manager

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/tinfoilsh/confidential-model-router/billing"
)

// A non-streaming answer too large to hold for the usage header is still
// billed from the usage in its body.
func TestProxyBillsResponseAboveUsageHeaderLimit(t *testing.T) {
	var mu sync.Mutex
	var reported strings.Builder
	ingestion := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		reported.Write(body)
		mu.Unlock()
	}))
	defer ingestion.Close()
	collector := billing.NewCollector(ingestion.URL, "test-router", "test-secret")
	defer collector.Stop()

	answer := `{"data":"` + strings.Repeat("a", int(maxUsageMetricsBodyBytes)) + `","usage":{"prompt_tokens":4242,"total_tokens":4242}}`
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, answer)
	}))
	defer backend.Close()
	target, _ := url.Parse(backend.URL)
	proxy := newProxy(target.Host, "test-model", nil, collector, newCircuitBreaker())
	proxy.Transport = http.DefaultTransport
	proxy.Director = func(req *http.Request) { req.URL.Scheme, req.URL.Host = target.Scheme, target.Host }

	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"input":"hello"}`))
	req.Header.Set("Authorization", "Bearer tk_customer")
	req.Header.Set(UsageMetricsRequestHeader, "true")
	recorder := httptest.NewRecorder()
	writer := &usageMetricsWriter{ResponseWriter: recorder}
	req = req.WithContext(context.WithValue(req.Context(), usageWriterKey{}, writer))
	proxy.ServeHTTP(writer, req)
	collector.Stop()

	if recorder.Code != http.StatusOK || recorder.Body.Len() != len(answer) {
		t.Fatalf("status %d, %d bytes of %d", recorder.Code, recorder.Body.Len(), len(answer))
	}
	if header := recorder.Header().Get(UsageMetricsResponseHeader); header != "" {
		t.Fatalf("usage header on a response above the limit: %q", header)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(reported.String(), `{"name":"input_tokens","quantity":4242}`) {
		t.Fatalf("no billing event with the usage of the response: %q", reported.String())
	}
}
