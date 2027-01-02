package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	log "github.com/sirupsen/logrus"

	"github.com/tinfoilsh/confidential-model-router/billing"
	"github.com/tinfoilsh/confidential-model-router/config"
	"github.com/tinfoilsh/confidential-model-router/tokencount"
)

func setupTestProxyWithModel(t *testing.T, handler http.Handler, modelName string) *httputil.ReverseProxy {
	t.Helper()
	backend := httptest.NewServer(handler)
	t.Cleanup(backend.Close)

	backendURL, _ := url.Parse(backend.URL)
	collector := billing.NewCollector("", "", "")
	t.Cleanup(collector.Stop)

	proxy := newProxy(backendURL.Host, modelName, nil, collector, newCircuitBreaker())
	proxy.Director = func(req *http.Request) {
		req.URL.Scheme = backendURL.Scheme
		req.URL.Host = backendURL.Host
	}
	proxy.Transport = http.DefaultTransport

	return proxy
}

func setupTestProxy(t *testing.T, handler http.Handler) *httputil.ReverseProxy {
	return setupTestProxyWithModel(t, handler, "test-model")
}

func TestProxyLogsTheFailureClassWithoutTransportDetails(t *testing.T) {
	var logs bytes.Buffer
	previous := log.StandardLogger().Out
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })
	proxy := setupTestProxy(t, http.NotFoundHandler())
	req := httptest.NewRequest(http.MethodPost, "/v1/convert/file", nil)
	const name = "confidential-report.pdf"
	err := fmt.Errorf("reading %s: %w", name, context.Canceled)
	proxy.ErrorHandler(httptest.NewRecorder(), req, err)
	if !strings.Contains(logs.String(), "canceled") || strings.Contains(logs.String(), name) {
		t.Fatalf("unexpected proxy log: %s", logs.String())
	}
}

func TestProxyClassifiesInterruptedResponseWithoutLoggingContent(t *testing.T) {
	var logs bytes.Buffer
	previous := log.StandardLogger().Out
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })
	proxy := setupTestProxy(t, http.NotFoundHandler())
	const prefix = "data: private-response\n\n"
	reset := &net.OpError{Op: "read", Err: fmt.Errorf("private-connection: %w", syscall.ECONNRESET)}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Request:    httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil),
		Body:       io.NopCloser(io.MultiReader(strings.NewReader(prefix), iotest.ErrReader(reset))),
	}
	if err := proxy.ModifyResponse(resp); err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if string(got) != prefix || !errors.Is(err, reset) {
		t.Fatalf("stream returned %q, %v", got, err)
	}
	if !strings.Contains(logs.String(), "reason=connection_reset") || strings.Contains(logs.String(), "private-") {
		t.Fatalf("unexpected stream log: %s", logs.String())
	}
}

// TestProxyDirector_RewritesHostHeader ensures the outbound Host header is
// set to the configured enclave host (not the inbound request's Host). Without
// this rewrite, subdomain-dispatching enclaves (e.g. confidential-realtime-models)
// receive Host: <router-public-host> via X-Forwarded-Host and 404.
func TestProxyDirector_RewritesHostHeader(t *testing.T) {
	const enclaveHost = "voxtral-tts.realtime.inf9.tinfoil.sh"

	collector := billing.NewCollector("", "", "")
	t.Cleanup(collector.Stop)

	proxy := newProxy(enclaveHost, "voxtral-tts", nil, collector, newCircuitBreaker())

	req := httptest.NewRequest("POST", "/v1/audio/speech", nil)
	req.Host = "inference.tinfoil.sh"
	req.URL.Scheme = "" // mimic the inbound request: scheme/host empty before director runs

	proxy.Director(req)

	if req.Host != enclaveHost {
		t.Fatalf("req.Host = %q, want %q (Host header must match target so subdomain enclaves can dispatch)", req.Host, enclaveHost)
	}
	if req.URL.Host != enclaveHost {
		t.Fatalf("req.URL.Host = %q, want %q", req.URL.Host, enclaveHost)
	}
	if req.URL.Scheme != "https" {
		t.Fatalf("req.URL.Scheme = %q, want %q", req.URL.Scheme, "https")
	}
}

func TestProxyUsageMetrics_IncludesCachedTokensForAllModels(t *testing.T) {
	proxy := setupTestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"choices":[],"usage":{"prompt_tokens":69,"completion_tokens":20,"total_tokens":89,"prompt_tokens_details":{"cached_tokens":64}}}`))
	}))

	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer test-key-1234567890")
	req.Header.Set(UsageMetricsRequestHeader, "true")
	rec := httptest.NewRecorder()
	wrapper := &usageMetricsWriter{ResponseWriter: rec}
	ctx := context.WithValue(req.Context(), usageWriterKey{}, wrapper)

	proxy.ServeHTTP(wrapper, req.WithContext(ctx))

	got := rec.Header().Get(UsageMetricsResponseHeader)
	want := "prompt=69,completion=20,total=89,cached_prompt_tokens=64,uncached_prompt_tokens=5,model=test-model"
	if got != want {
		t.Fatalf("usage header = %q, want %q", got, want)
	}
}

func TestProxyUsageMetrics_IncludesRequestPriceWithoutUsage(t *testing.T) {
	proxy := setupTestProxyWithModel(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("response body"))
	}), "request-priced-model")

	req := httptest.NewRequest("POST", "/v1/audio/speech", nil)
	req.Header.Set(UsageMetricsRequestHeader, "true")
	rec := httptest.NewRecorder()
	wrapper := &usageMetricsWriter{
		ResponseWriter: rec,
		pricing:        &ModelPricing{RequestPrice: 0.02},
	}
	ctx := context.WithValue(req.Context(), usageWriterKey{}, wrapper)

	proxy.ServeHTTP(wrapper, req.WithContext(ctx))

	got := rec.Header().Get(UsageMetricsResponseHeader)
	want := "prompt=0,completion=0,total=0,model=request-priced-model,cost_usd=0.02"
	if got != want {
		t.Fatalf("usage header = %q, want %q", got, want)
	}
}

func TestProxyUsageMetrics_OmitsUnknownTokenCostWithoutUsage(t *testing.T) {
	proxy := setupTestProxyWithModel(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("response body"))
	}), "token-priced-model")

	req := httptest.NewRequest("POST", "/v1/audio/speech", nil)
	req.Header.Set(UsageMetricsRequestHeader, "true")
	rec := httptest.NewRecorder()
	wrapper := &usageMetricsWriter{
		ResponseWriter: rec,
		pricing: &ModelPricing{
			InputTokenPricePer1M: 0.15,
			RequestPrice:         0.02,
		},
	}
	ctx := context.WithValue(req.Context(), usageWriterKey{}, wrapper)

	proxy.ServeHTTP(wrapper, req.WithContext(ctx))

	if got := rec.Header().Get(UsageMetricsResponseHeader); got != "" {
		t.Fatalf("expected unknown cost to be omitted, got %q", got)
	}
}

func TestProxyUsageMetrics_IncludesRequestPriceInTrailerWithoutUsage(t *testing.T) {
	proxy := setupTestProxyWithModel(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("data: [DONE]\n\n"))
	}), "request-priced-model")
	enclave := &Enclave{
		host:      "test-enclave",
		modelName: "request-priced-model",
		proxy:     proxy,
		pricing: func(string) (ModelPricing, bool) {
			return ModelPricing{RequestPrice: 0.02}, true
		},
	}
	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	req.Header.Set(UsageMetricsRequestHeader, "true")
	rec := httptest.NewRecorder()

	reserveTestDispatch(t, enclave)
	defer enclave.ReleaseDispatch()
	enclave.ServeHTTP(rec, req)

	got := rec.Header().Get(UsageMetricsResponseHeader)
	want := "prompt=0,completion=0,total=0,model=request-priced-model,cost_usd=0.02"
	if got != want {
		t.Fatalf("usage trailer = %q, want %q", got, want)
	}
}

// --- Circuit breaker tests ---

func TestCircuitBreaker_StartsClosed(t *testing.T) {
	cb := newCircuitBreaker()
	if cb.State() != cbClosed {
		t.Fatalf("expected closed, got %d", cb.State())
	}
	if !cb.Closed() {
		t.Fatal("expected closed")
	}
}

func TestCircuitBreaker_OpensAfterThreshold(t *testing.T) {
	cb := newCircuitBreaker()
	for i := 0; i < cbFailureThreshold-1; i++ {
		cb.RecordFailure()
		if cb.State() != cbClosed {
			t.Fatalf("expected closed after %d failures, got %d", i+1, cb.State())
		}
	}
	cb.RecordFailure()
	if cb.State() != cbOpen {
		t.Fatalf("expected open after %d failures, got %d", cbFailureThreshold, cb.State())
	}
	if cb.Closed() {
		t.Fatal("expected not closed when open")
	}
}

func TestCircuitBreaker_SuccessResetsClosed(t *testing.T) {
	cb := newCircuitBreaker()
	for i := 0; i < cbFailureThreshold; i++ {
		cb.RecordFailure()
	}
	if cb.State() != cbOpen {
		t.Fatal("expected open")
	}
	cb.RecordSuccess()
	if cb.State() != cbClosed {
		t.Fatalf("expected closed after success, got %d", cb.State())
	}
	if cb.ConsecutiveFailures() != 0 {
		t.Fatalf("expected 0 failures after success, got %d", cb.ConsecutiveFailures())
	}
}

func TestCircuitBreaker_ClaimProbeAfterCooldown(t *testing.T) {
	cb := newCircuitBreaker()
	for i := 0; i < cbFailureThreshold; i++ {
		cb.RecordFailure()
	}
	if _, ok := cb.ClaimProbe(); ok {
		t.Fatal("should not probe before cooldown")
	}
	// Simulate cooldown by backdating lastFailureNano
	cb.lastFailureNano.Store(time.Now().Add(-cbCooldown - time.Second).UnixNano())

	if _, ok := cb.ClaimProbe(); !ok {
		t.Fatal("expected probe after cooldown")
	}
	if cb.State() != cbHalfOpen {
		t.Fatalf("expected half-open, got %d", cb.State())
	}
	// Second call should return false (only one probe allowed)
	if _, ok := cb.ClaimProbe(); ok {
		t.Fatal("expected no second probe while half-open")
	}
}

func TestCircuitBreaker_HalfOpenToClosedOnSuccess(t *testing.T) {
	cb := newCircuitBreaker()
	for i := 0; i < cbFailureThreshold; i++ {
		cb.RecordFailure()
	}
	cb.lastFailureNano.Store(time.Now().Add(-cbCooldown - time.Second).UnixNano())
	cb.ClaimProbe() // transition to half-open

	cb.RecordSuccess()
	if cb.State() != cbClosed {
		t.Fatalf("expected closed after half-open success, got %d", cb.State())
	}
}

func TestCircuitBreaker_HalfOpenToOpenOnFailure(t *testing.T) {
	cb := newCircuitBreaker()
	for i := 0; i < cbFailureThreshold; i++ {
		cb.RecordFailure()
	}
	cb.lastFailureNano.Store(time.Now().Add(-cbCooldown - time.Second).UnixNano())
	cb.ClaimProbe() // transition to half-open

	cb.RecordFailure()
	if cb.State() != cbOpen {
		t.Fatalf("expected open after half-open failure, got %d", cb.State())
	}
}

func TestCircuitBreaker_AbortProbeReturnsToOpen(t *testing.T) {
	cb := newCircuitBreaker()
	for i := 0; i < cbFailureThreshold; i++ {
		cb.RecordFailure()
	}
	cb.lastFailureNano.Store(time.Now().Add(-cbCooldown - time.Second).UnixNano())
	token, ok := cb.ClaimProbe()
	if !ok {
		t.Fatal("expected probe after cooldown")
	}
	failures := cb.ConsecutiveFailures()

	if cb.AbortProbe(token - 1) {
		t.Fatal("a stale token must not abort the current probe")
	}
	if !cb.AbortProbe(token) {
		t.Fatal("expected claimed probe to abort")
	}
	if cb.State() != cbOpen {
		t.Fatalf("expected open after abort, got %d", cb.State())
	}
	if cb.ConsecutiveFailures() != failures {
		t.Fatalf("abort changed failure count: got %d, want %d", cb.ConsecutiveFailures(), failures)
	}
	if _, ok := cb.ClaimProbe(); ok {
		t.Fatal("should restart cooldown after abort")
	}
}

// TestProxyCancellationReleasesRecoveryProbe pins that a client
// cancellation on the public proxy path returns a claimed recovery probe
// to open instead of stranding the breaker half-open forever — but only
// when the cancelled request owns the claim.
func TestProxyCancellationReleasesRecoveryProbe(t *testing.T) {
	cb := newCircuitBreaker()
	for i := 0; i < cbFailureThreshold; i++ {
		cb.RecordFailure()
	}
	cb.lastFailureNano.Store(time.Now().Add(-cbCooldown - time.Second).UnixNano())
	token, ok := cb.ClaimProbe()
	if !ok {
		t.Fatal("expected probe claim after cooldown")
	}
	claim := &ProbeClaim{cb: cb, token: token, modelName: "probe-model", host: "probe-host.test"}

	collector := billing.NewCollector("", "", "")
	t.Cleanup(collector.Stop)
	proxy := newProxy("probe-host.test", "probe-model", nil, collector, cb)

	// A cancelled request that does not own the claim must leave the
	// in-flight probe alone.
	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	rec := httptest.NewRecorder()
	proxy.ErrorHandler(rec, req, context.Canceled)
	if cb.State() != cbHalfOpen {
		t.Fatalf("breaker state = %d, want half-open (probe not owned by canceller)", cb.State())
	}

	// The owning request's cancellation releases it.
	req = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	req = req.WithContext(WithProbeClaim(req.Context(), claim))
	rec = httptest.NewRecorder()
	proxy.ErrorHandler(rec, req, context.Canceled)

	if cb.State() != cbOpen {
		t.Fatalf("breaker state = %d, want open after cancelled probe", cb.State())
	}
	if _, ok := cb.ClaimProbe(); ok {
		t.Fatal("cooldown must restart after a cancelled probe")
	}
}

// TestProxyOversizedBodyIsClientError pins that a MaxBytesReader trip
// during the outbound copy answers 413 and records no backend failure, so
// cheap oversized uploads cannot open a healthy enclave's breaker.
func TestProxyOversizedBodyIsClientError(t *testing.T) {
	cb := newCircuitBreaker()
	collector := billing.NewCollector("", "", "")
	t.Cleanup(collector.Stop)
	proxy := newProxy("oversize-host.test", "oversize-model", nil, collector, cb)

	req := httptest.NewRequest("POST", "/v1/audio/transcriptions", nil)
	rec := httptest.NewRecorder()
	proxy.ErrorHandler(rec, req, &http.MaxBytesError{Limit: 1})

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusRequestEntityTooLarge)
	}
	if got := cb.ConsecutiveFailures(); got != 0 {
		t.Fatalf("breaker failures = %d, want 0 (client fault)", got)
	}
	if cb.State() != cbClosed {
		t.Fatalf("breaker state = %d, want closed", cb.State())
	}
}

func TestCircuitBreaker_SuccessResetsFailureCount(t *testing.T) {
	cb := newCircuitBreaker()
	cb.RecordFailure()
	cb.RecordFailure()
	if cb.ConsecutiveFailures() != 2 {
		t.Fatalf("expected 2 failures, got %d", cb.ConsecutiveFailures())
	}
	cb.RecordSuccess()
	if cb.ConsecutiveFailures() != 0 {
		t.Fatalf("expected 0 failures after success, got %d", cb.ConsecutiveFailures())
	}
	// Verify it takes full threshold again to trip
	for i := 0; i < cbFailureThreshold; i++ {
		cb.RecordFailure()
	}
	if cb.State() != cbOpen {
		t.Fatal("expected open after fresh threshold failures")
	}
}

// --- Slow header tripper tests ---

func TestSlowHeaderTripper_FastResponse_NoCallback(t *testing.T) {
	var called atomic.Bool
	tripper := &slowHeaderTripper{
		base:    http.DefaultTransport,
		timeout: 100 * time.Millisecond,
		onSlow: func() {
			called.Store(true)
		},
	}

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	req, _ := http.NewRequest("GET", backend.URL, nil)
	resp, err := tripper.RoundTrip(req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	resp.Body.Close()

	// Give a bit of time to ensure callback wasn't called
	time.Sleep(150 * time.Millisecond)
	if called.Load() {
		t.Fatal("onSlow should not be called for fast responses")
	}
}

func TestSlowHeaderTripper_SlowResponse_CallbackFired(t *testing.T) {
	called := make(chan struct{}, 1)
	tripper := &slowHeaderTripper{
		base:    http.DefaultTransport,
		timeout: 50 * time.Millisecond,
		onSlow: func() {
			called <- struct{}{}
		},
	}

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	req, _ := http.NewRequest("GET", backend.URL, nil)
	resp, err := tripper.RoundTrip(req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	resp.Body.Close()

	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatal("onSlow should be called for slow responses")
	}
}

func TestSlowHeaderTripper_SlowResponse_RequestNotKilled(t *testing.T) {
	tripper := &slowHeaderTripper{
		base:    http.DefaultTransport,
		timeout: 50 * time.Millisecond,
		onSlow:  func() {},
	}

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer backend.Close()

	req, _ := http.NewRequest("GET", backend.URL, nil)
	resp, err := tripper.RoundTrip(req)
	if err != nil {
		t.Fatalf("request was killed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSlowHeaderTripper_CancelAfterSlow_CallsOnHang(t *testing.T) {
	var hung atomic.Bool
	tripper := &slowHeaderTripper{
		base:    http.DefaultTransport,
		timeout: 40 * time.Millisecond,
		onSlow:  func() {},
		onHang:  func() { hung.Store(true) },
	}

	started := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer backend.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", backend.URL, nil)
	if err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	go func() {
		_, rtErr := tripper.RoundTrip(req)
		errCh <- rtErr
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("backend never received request")
	}
	time.Sleep(80 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected cancel error")
		}
		if classifyProxyError(err) != "canceled" {
			t.Fatalf("classify = %q, want canceled", classifyProxyError(err))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RoundTrip did not return")
	}
	if !hung.Load() {
		t.Fatal("onHang should fire when canceled after the header timeout")
	}
}

func TestSlowHeaderTripper_CancelBeforeSlow_NoOnHang(t *testing.T) {
	var hung atomic.Bool
	tripper := &slowHeaderTripper{
		base:    http.DefaultTransport,
		timeout: 2 * time.Second,
		onSlow:  func() {},
		onHang:  func() { hung.Store(true) },
	}

	started := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer backend.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", backend.URL, nil)
	if err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	go func() {
		_, rtErr := tripper.RoundTrip(req)
		errCh <- rtErr
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("backend never received request")
	}
	cancel()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected cancel error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RoundTrip did not return")
	}
	if hung.Load() {
		t.Fatal("onHang should not fire for an impatient cancel")
	}
}

func TestSlowHeaderTripper_SlowSuccess_NoOnHang(t *testing.T) {
	var hung atomic.Bool
	tripper := &slowHeaderTripper{
		base:    http.DefaultTransport,
		timeout: 40 * time.Millisecond,
		onSlow:  func() {},
		onHang:  func() { hung.Store(true) },
	}

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(80 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	req, _ := http.NewRequest("GET", backend.URL, nil)
	resp, err := tripper.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if hung.Load() {
		t.Fatal("onHang should not fire when headers eventually arrive")
	}
}

func TestSlowHeaderTripper_NonCancelErrorAfterSlow_NoOnHang(t *testing.T) {
	var hung atomic.Bool
	tripper := &slowHeaderTripper{
		base: roundTripFunc(func(*http.Request) (*http.Response, error) {
			time.Sleep(80 * time.Millisecond)
			return nil, fmt.Errorf("connection reset")
		}),
		timeout: 40 * time.Millisecond,
		onSlow:  func() {},
		onHang:  func() { hung.Store(true) },
	}

	req, _ := http.NewRequest("GET", "http://example.invalid", nil)
	_, err := tripper.RoundTrip(req)
	if err == nil {
		t.Fatal("expected error")
	}
	if hung.Load() {
		t.Fatal("onHang is only for canceled-after-slow; other errors are counted by ErrorHandler")
	}
}

func tokenHistogramState(t *testing.T, o prometheus.Observer) (count uint64, sum float64) {
	t.Helper()
	m, ok := o.(prometheus.Metric)
	if !ok {
		t.Fatalf("observer is not a metric: %T", o)
	}
	pb := &dto.Metric{}
	if err := m.Write(pb); err != nil {
		t.Fatalf("failed to read histogram: %v", err)
	}
	return pb.GetHistogram().GetSampleCount(), pb.GetHistogram().GetSampleSum()
}

func tokenCounterState(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	pb := &dto.Metric{}
	if err := c.Write(pb); err != nil {
		t.Fatalf("failed to read counter: %v", err)
	}
	return pb.GetCounter().GetValue()
}

func TestObserveTokenUsage(t *testing.T) {
	const model = "token-usage-test"
	ctx := WithTokenMetricLabels(context.Background(), "reserved", "configured")
	observeTokenUsage(ctx, model, true, &tokencount.Usage{
		PromptTokens:        1200,
		CompletionTokens:    340,
		PromptTokensDetails: &tokencount.PromptTokensDetails{CachedTokens: 900},
	})

	count, sum := tokenHistogramState(t, RequestPromptTokens.WithLabelValues(model, "reserved", "configured", "streaming"))
	if count != 1 || sum != 1200 {
		t.Errorf("prompt histogram: got count=%d sum=%v, want 1/1200", count, sum)
	}
	count, sum = tokenHistogramState(t, RequestCompletionTokens.WithLabelValues(model, "reserved", "configured", "streaming"))
	if count != 1 || sum != 340 {
		t.Errorf("completion histogram: got count=%d sum=%v, want 1/340", count, sum)
	}

	if got := tokenCounterState(t, RequestCachedPromptTokensTotal.WithLabelValues(model, "reserved", "configured", "streaming")); got != 900 {
		t.Errorf("cached counter: got %v, want 900", got)
	}

	// Non-streaming lands on its own series; usage without cached-token
	// details counts as fully uncached.
	observeTokenUsage(ctx, model, false, &tokencount.Usage{PromptTokens: 80, CompletionTokens: 20})
	count, sum = tokenHistogramState(t, RequestPromptTokens.WithLabelValues(model, "reserved", "configured", "non_streaming"))
	if count != 1 || sum != 80 {
		t.Errorf("non-streaming prompt histogram: got count=%d sum=%v, want 1/80", count, sum)
	}
	if got := tokenCounterState(t, RequestCachedPromptTokensTotal.WithLabelValues(model, "reserved", "configured", "non_streaming")); got != 0 {
		t.Errorf("non-streaming cached counter: got %v, want 0", got)
	}

	// A context without labels must not observe anything.
	observeTokenUsage(context.Background(), model, true, &tokencount.Usage{PromptTokens: 999})
	count, _ = tokenHistogramState(t, RequestPromptTokens.WithLabelValues(model, "reserved", "configured", "streaming"))
	if count != 1 {
		t.Errorf("unlabeled context observed: count=%d, want 1", count)
	}
}

func TestPromptUsageRecord(t *testing.T) {
	_, p := WithPromptUsage(context.Background())
	if _, seen := p.Uncached(); seen {
		t.Fatal("fresh PromptUsage reports usage seen")
	}
	var nilUsage *PromptUsage
	nilUsage.Record(&tokencount.Usage{PromptTokens: 10})
	if _, seen := nilUsage.Uncached(); seen {
		t.Fatal("nil PromptUsage reports usage seen")
	}

	p.Record(&tokencount.Usage{CompletionTokens: 40})
	if _, seen := p.Uncached(); seen {
		t.Fatal("completion-only usage marked prompt usage seen")
	}

	p.Record(&tokencount.Usage{
		PromptTokens:        12000,
		PromptTokensDetails: &tokencount.PromptTokensDetails{CachedTokens: 9000},
	})
	if got, seen := p.Uncached(); !seen || got != 3000 {
		t.Fatalf("Uncached() = %d, %t; want 3000, true", got, seen)
	}

	responses := &tokencount.Usage{
		InputTokens:        6000,
		InputTokensDetails: &tokencount.PromptTokensDetails{CachedTokens: 5500},
	}
	responses.Normalize()
	p.Record(responses)
	if got, seen := p.Uncached(); !seen || got != 500 {
		t.Fatalf("Responses usage: Uncached() = %d, %t; want 500, true", got, seen)
	}

	p.Record(&tokencount.Usage{PromptTokens: 700})
	if got, seen := p.Uncached(); !seen || got != 700 {
		t.Fatalf("Uncached() = %d, %t; want 700, true", got, seen)
	}
}

// TestProxyNormalizesBackendErrorBodies pins that a non-2xx backend
// response is rewritten into the OpenAI error envelope with its status
// preserved, while successful and streaming responses are left alone.
func TestProxyNormalizesBackendErrorBodies(t *testing.T) {
	cb := newCircuitBreaker()
	collector := billing.NewCollector("", "", "")
	t.Cleanup(collector.Stop)
	proxy := newProxy("err-host.test", "err-model", nil, collector, cb)

	mkResp := func(status int, contentType, body string) *http.Response {
		req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		header := http.Header{}
		header.Set("Content-Type", contentType)
		return &http.Response{
			StatusCode:    status,
			Header:        header,
			Body:          io.NopCloser(strings.NewReader(body)),
			ContentLength: int64(len(body)),
			Request:       req,
		}
	}

	t.Run("vllm error is normalized", func(t *testing.T) {
		resp := mkResp(http.StatusBadRequest, "application/json",
			`{"object":"error","message":"maximum context length exceeded","type":"BadRequestError","param":null,"code":400}`)
		if err := proxy.ModifyResponse(resp); err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		var envelope ErrorEnvelope
		if err := json.Unmarshal(body, &envelope); err != nil {
			t.Fatalf("body is not an envelope: %s", body)
		}
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status = %d", resp.StatusCode)
		}
		if envelope.Error.Message != "maximum context length exceeded" || envelope.Error.Type != ErrTypeInvalidRequest {
			t.Fatalf("envelope = %+v", envelope.Error)
		}
		if got := resp.Header.Get("Content-Length"); got != strconv.Itoa(len(body)) {
			t.Fatalf("Content-Length = %q, body len %d", got, len(body))
		}
	})

	t.Run("unrecognized error body is replaced", func(t *testing.T) {
		resp := mkResp(http.StatusInternalServerError, "text/plain", "Internal Server Error")
		if err := proxy.ModifyResponse(resp); err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		if strings.Contains(string(body), "Internal Server Error") {
			t.Fatalf("raw backend body leaked: %s", body)
		}
		var envelope ErrorEnvelope
		if err := json.Unmarshal(body, &envelope); err != nil || envelope.Error.Code == nil || *envelope.Error.Code != ErrCodeUpstreamError {
			t.Fatalf("envelope = %s", body)
		}
	})

	t.Run("streaming error body is untouched", func(t *testing.T) {
		original := `data: {"error":{"message":"mid-stream"}}` + "\n\n"
		resp := mkResp(http.StatusInternalServerError, "text/event-stream", original)
		if err := proxy.ModifyResponse(resp); err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		if string(body) != original {
			t.Fatalf("streaming body changed: %s", body)
		}
	})

	t.Run("encoded error body is untouched", func(t *testing.T) {
		original := "\x1f\x8b-not-really-gzip"
		resp := mkResp(http.StatusBadRequest, "application/json", original)
		resp.Header.Set("Content-Encoding", "gzip")
		if err := proxy.ModifyResponse(resp); err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		if string(body) != original || resp.Header.Get("Content-Encoding") != "gzip" {
			t.Fatalf("encoded body or header changed: %q %q", body, resp.Header.Get("Content-Encoding"))
		}
	})

	t.Run("success body is untouched", func(t *testing.T) {
		original := `{"id":"x","choices":[]}`
		resp := mkResp(http.StatusOK, "application/json", original)
		if err := proxy.ModifyResponse(resp); err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		if string(body) != original {
			t.Fatalf("success body changed: %s", body)
		}
	})
}

func TestAddModelSeedsUnavailableCounter(t *testing.T) {
	const model = "unavailable-seed-test"
	t.Cleanup(func() { ModelUnavailableTotal.DeleteLabelValues(model) })
	before := testutil.CollectAndCount(ModelUnavailableTotal)
	em := &EnclaveManager{models: &sync.Map{}}
	em.addModel(model, config.Model{})
	if got := testutil.CollectAndCount(ModelUnavailableTotal); got != before+1 {
		t.Fatalf("series count = %d, want %d", got, before+1)
	}
}
