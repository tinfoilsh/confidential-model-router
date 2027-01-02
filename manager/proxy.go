package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	stdlog "log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/tinfoilsh/confidential-model-router/billing"
	"github.com/tinfoilsh/confidential-model-router/tokencount"
	"github.com/tinfoilsh/tinfoil-go"
)

const (
	// responseHeaderTimeout is the maximum time to wait for the backend to
	// start responding (send response headers). This catches hanging backends
	// without affecting long-running streaming responses, since the timeout
	// only applies before the first byte is received.
	responseHeaderTimeout = 60 * time.Second

	// UsageMetricsRequestHeader is the request header clients set to request usage metrics
	UsageMetricsRequestHeader = "X-Tinfoil-Request-Usage-Metrics"
	// UsageMetricsResponseHeader is the response header (or trailer) containing usage metrics
	UsageMetricsResponseHeader = "X-Tinfoil-Usage-Metrics"
	// ModelRequestHeader optionally names the model the client intends to
	// call; when set it must match the model field in the request body. The
	// router sets it to the resolved model on every request it forwards.
	ModelRequestHeader = "X-Tinfoil-Model"
	// MaxOutputTokensRequestHeader optionally sets the output-token limit on
	// generation endpoints, replacing any limit in the request body.
	MaxOutputTokensRequestHeader = "X-Tinfoil-Max-Output-Tokens"
	// CompletionCountRequestHeader optionally sets the chat completion count,
	// replacing n in the request body.
	CompletionCountRequestHeader = "X-Tinfoil-Completion-Count"
	AllowedToolsRequestHeader    = "X-Tinfoil-Allowed-Tools"
	ClientRequestIDHeader        = "X-Tinfoil-Client-Request-Id"
	// PriorityRequestHeader carries the queue priority the router assigns to
	// a request, for model servers that read it from a header. A caller's own
	// value is removed.
	PriorityRequestHeader = "X-Tinfoil-Priority"
	// maxUsageMetricsBodyBytes caps buffering for non-streaming usage extraction.
	maxUsageMetricsBodyBytes = int64(10 << 20)
	// websearchModel is charged per-request in addition to per-token.
	websearchModel         = "websearch"
	privacyFilterModel     = "pii-filter"
	billableRequestsHeader = "X-Tinfoil-Billable-Requests"
)

// tokenLabelsKey carries the landing pool and priority class from the
// dispatch site to the proxy's usage handler — the only place per-request
// token counts are known.
type tokenLabelsKey struct{}

type tokenLabels struct{ pool, priority string }

// WithTokenMetricLabels attaches the labels used on the per-request token
// histograms. Requests dispatched without them (tool-loop internals,
// websocket sessions) are not observed.
func WithTokenMetricLabels(ctx context.Context, pool, priority string) context.Context {
	return context.WithValue(ctx, tokenLabelsKey{}, tokenLabels{pool: pool, priority: priority})
}

type promptUsageKey struct{}

// PromptUsage carries a request's uncached prompt tokens from the usage
// handler to the latency writer.
type PromptUsage struct {
	uncached atomic.Int64 // -1 until usage is seen
}

// WithPromptUsage attaches a PromptUsage to ctx; retried replays share it.
func WithPromptUsage(ctx context.Context) (context.Context, *PromptUsage) {
	p := &PromptUsage{}
	p.uncached.Store(-1)
	return context.WithValue(ctx, promptUsageKey{}, p), p
}

// Record ignores usage without prompt tokens and is safe on a nil receiver.
func (p *PromptUsage) Record(usage *tokencount.Usage) {
	if p == nil || usage.PromptTokens <= 0 {
		return
	}
	cached, _ := usage.CachedPromptTokens()
	p.uncached.Store(int64(usage.PromptTokens - cached))
}

// Uncached returns prompt minus cached tokens and whether usage was seen.
func (p *PromptUsage) Uncached() (int, bool) {
	if p == nil {
		return 0, false
	}
	v := p.uncached.Load()
	return int(v), v >= 0
}

func promptUsageFrom(ctx context.Context) *PromptUsage {
	p, _ := ctx.Value(promptUsageKey{}).(*PromptUsage)
	return p
}

func observeTokenUsage(ctx context.Context, model string, streaming bool, usage *tokencount.Usage) {
	labels, ok := ctx.Value(tokenLabelsKey{}).(tokenLabels)
	if !ok {
		return
	}
	stream := "non_streaming"
	if streaming {
		stream = "streaming"
	}
	RequestPromptTokens.WithLabelValues(model, labels.pool, labels.priority, stream).
		Observe(float64(usage.PromptTokens))
	RequestCompletionTokens.WithLabelValues(model, labels.pool, labels.priority, stream).
		Observe(float64(usage.CompletionTokens))
	cached, _ := usage.CachedPromptTokens()
	RequestCachedPromptTokensTotal.WithLabelValues(model, labels.pool, labels.priority, stream).
		Add(float64(cached))
}

// classifyProxyError maps a transport-level error to a bounded set of reason
// labels for Prometheus. The raw error message is logged but not exposed as a
// label to avoid unbounded cardinality.
func classifyProxyError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, tinfoil.ErrAttestation) {
		return "tls_mismatch"
	}
	if errors.Is(err, tinfoil.ErrConfiguration) {
		return "tls_error"
	}
	var netErr *net.OpError
	if errors.As(err, &netErr) {
		if errors.Is(netErr.Err, syscall.ECONNREFUSED) {
			return "connection_refused"
		}
		if errors.Is(netErr.Err, syscall.ECONNRESET) {
			return "connection_reset"
		}
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "dns_error"
	}
	return "transport_error"
}

func httpFailureReason(statusCode int) string {
	return fmt.Sprintf("http_%d", statusCode)
}

// ReverseProxy passes formatted strings to ErrorLog. Classify read errors
// here while the original transport error is still available.
type proxyResponseBody struct {
	io.ReadCloser
	model, host string
}

func (b *proxyResponseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF && !errors.Is(err, context.Canceled) {
		log.WithFields(log.Fields{
			"model":   b.model,
			"enclave": b.host,
			"reason":  classifyProxyError(err),
		}).Warn("proxy response read failed")
	}
	return n, err
}

// billingCloser wraps a response body and emits a zero-token billing event
// on Close() if the usageHandler was never called. This ensures per-request
// models (e.g. docling, whisper) that don't return usage fields still
// generate billing events.
type billingCloser struct {
	io.ReadCloser
	handlerCalled *atomic.Bool
	emitEvent     func()
	once          sync.Once
}

func (b *billingCloser) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(func() {
		if !b.handlerCalled.Load() {
			b.emitEvent()
		}
	})
	return err
}

// slowHeaderTripper wraps an http.RoundTripper and passively detects when a
// backend takes longer than the configured timeout to send response headers.
// Unlike a hard timeout, the request is never killed — onSlow is observational
// (metrics / logs) while the request continues. If the request is later
// canceled without headers, onHang feeds the breaker. Impatient cancels
// before the timeout do not.
type slowHeaderTripper struct {
	base    http.RoundTripper
	timeout time.Duration
	onSlow  func()
	onHang  func()
}

func (t *slowHeaderTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	onSlow := t.onSlow
	if onSlow == nil {
		onSlow = func() {}
	}
	timer := time.AfterFunc(t.timeout, onSlow)
	resp, err := t.base.RoundTrip(req)
	fired := !timer.Stop()
	if t.onHang != nil && err != nil && fired && classifyProxyError(err) == "canceled" {
		t.onHang()
	}
	return resp, err
}

// publishBreakerState republishes the breaker gauge after a request
// outcome — unless the enclave was retired: its series was deleted at
// shutdown and a draining request must not resurrect it.
func publishBreakerState(modelName, host string, cb *circuitBreaker) {
	cb.publishIfActive(func(state cbState) {
		CircuitBreakerState.WithLabelValues(modelName, host).Set(float64(state))
	})
}

func newProxy(host, modelName string, client http.RoundTripper, billingCollector *billing.Collector, cb *circuitBreaker) *httputil.ReverseProxy {
	recordFailure := func(reason string) {
		ProxyFailureTotal.WithLabelValues(modelName, host, reason).Inc()
		cb.RecordFailure()
		publishBreakerState(modelName, host, cb)
	}
	recordSuccess := func() {
		cb.RecordSuccess()
		ProxySuccessTotal.WithLabelValues(modelName, host).Inc()
		publishBreakerState(modelName, host, cb)
	}

	transport := &slowHeaderTripper{
		base:    client,
		timeout: responseHeaderTimeout,
		onSlow: func() {
			log.WithFields(log.Fields{
				"model":   modelName,
				"enclave": host,
				"timeout": responseHeaderTimeout,
			}).Warn("backend slow: response headers not received within timeout")
			// Observational: thinking models routinely exceed this timeout
			// and still succeed. Does not feed the breaker by itself.
			SlowHeadersTotal.WithLabelValues(modelName, host).Inc()
		},
		// Hung replica: headers never arrived, then the request ended as a
		// cancel (client give-up / disconnect). Same class as a client
		// deadline (reason=timeout), which already trips the breaker —
		// not a new client-controlled signal. ErrorHandler still treats
		// cancel as non-failure so this is the only increment for this
		// request. Consecutive-failure + success reset still apply.
		onHang: func() {
			recordFailure("canceled_after_slow")
		},
	}
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{
		Scheme: "https",
		Host:   host,
	})
	// ReverseProxy's body-copy diagnostics interpolate the raw reader error.
	proxy.ErrorLog = stdlog.New(io.Discard, "", 0)
	// Set the outbound Host header to targetso downstream shims see the original host name.
	defaultDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		defaultDirector(req)
		req.Host = host
	}
	proxy.Transport = transport
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if errors.Is(err, errRetryReplica) {
			return
		}
		// A body-limit trip during the outbound copy (chunked uploads pass
		// the router's Content-Length pre-check) is a client fault: answer
		// 413 and leave the breaker alone, or cheap oversized uploads could
		// take a healthy backend out of rotation. Like a cancellation, a
		// tripped recovery probe must still return the breaker to open.
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			log.WithFields(log.Fields{
				"model":   modelName,
				"enclave": host,
			}).Warn("request body exceeded limit while proxying")
			ProbeClaimFromContext(r.Context()).Abort()
			WriteAPIError(w, &ErrBodyTooLarge)
			return
		}

		reason := classifyProxyError(err)
		log.WithFields(log.Fields{
			"model":   modelName,
			"enclave": host,
			"reason":  reason,
		}).Error("proxy error")
		// Client cancellations aren't backend faults — track in a dedicated
		// counter, don't trip the breaker. A cancelled recovery probe must
		// still return the breaker to open, or it strands half-open forever;
		// only the request that owns the claim may release it.
		if reason == "canceled" {
			ClientCancellationsTotal.WithLabelValues(modelName, host).Inc()
			ProbeClaimFromContext(r.Context()).Abort()
		} else {
			recordFailure(reason)
		}
		WriteAPIError(w, &ErrUpstream)
	}

	// Add token extraction and billing via ModifyResponse
	prepareResponse := func(resp *http.Response) error {
		if resp.StatusCode >= 500 {
			recordFailure(httpFailureReason(resp.StatusCode))
		} else {
			recordSuccess()
		}
		if resp.StatusCode == http.StatusBadGateway {
			if retry, ok := resp.Request.Context().Value(replicaRetryKey{}).(func() bool); ok && retry() {
				return errRetryReplica
			}
		}

		// Extract request details that we'll need for billing
		req := resp.Request
		authHeader := req.Header.Get("Authorization")
		userID := ""
		apiKey := ""
		if authHeader != "" {
			// Extract API key from "Bearer <api_key>" format
			if apiKey = BearerToken(authHeader); apiKey != "" {
				// For user ID, we can use a placeholder or the API key itself
				userID = "authenticated_user"
			}
		}

		requestID := resp.Header.Get("X-Request-Id")
		if requestID == "" {
			requestID = resp.Header.Get("X-Request-ID")
		}

		requestPath := req.URL.Path
		streaming := strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")

		emitZeroTokenEvent := func() {
			if billingCollector == nil || apiKey == "" {
				return
			}
			billingCollector.AddEvent(billing.Event{
				Timestamp:        time.Now(),
				UserID:           userID,
				APIKey:           apiKey,
				Model:            modelName,
				RequestID:        requestID,
				ClientRequestID:  billing.ClientRequestID(req.Context()),
				Enclave:          host,
				RequestPath:      requestPath,
				Streaming:        streaming,
				CustomerRequests: billing.CustomerRequests(req.Context()),
			})
		}

		// WebSocket/protocol upgrade: the reverse proxy will hijack both
		// connections and copy bidirectionally after this callback returns.
		// We must not touch the body or wrap it, but still emit a billing event.
		if resp.StatusCode == http.StatusSwitchingProtocols {
			emitZeroTokenEvent()
			return nil
		}

		// Backend errors carry no usage to bill and are never streams, so
		// rewrite them into the OpenAI error envelope and stop here. An
		// encoded body cannot be inspected without decoding it first;
		// those are forwarded as-is.
		if resp.StatusCode >= http.StatusBadRequest && !streaming && resp.Header.Get("Content-Encoding") == "" {
			normalizeUpstreamErrorResponse(resp, modelName, host)
			return nil
		}

		// Check if client requested usage metrics in response header/trailer
		usageMetricsRequested := req.Header.Get(UsageMetricsRequestHeader) == "true"
		var responsePricing *ModelPricing
		if wrapper, ok := req.Context().Value(usageWriterKey{}).(*usageMetricsWriter); ok {
			responsePricing = wrapper.pricing
		}
		// This model reports usage at its endpoint; proxying it must not emit
		// a second router:model_request event for the same inference.
		if modelName == privacyFilterModel {
			if usageMetricsRequested && resp.StatusCode == http.StatusOK {
				if resp.Header.Get(billableRequestsHeader) != "1" {
					responsePricing = nil
				}
				resp.Header.Set(UsageMetricsResponseHeader, FormatUsage(&tokencount.Usage{}, modelName, responsePricing, nil))
			}
			return nil
		}
		if streaming && usageMetricsRequested {
			addTrailerHeader(resp.Header, UsageMetricsResponseHeader)
			if wrapper, ok := req.Context().Value(usageWriterKey{}).(*usageMetricsWriter); ok {
				wrapper.EnableTrailer()
			}
		}

		var handlerCalled atomic.Bool
		if !streaming && usageMetricsRequested && resp.StatusCode == http.StatusOK &&
			responsePricing != nil && responsePricing.CostKnownWithoutUsage() {
			resp.Header.Set(UsageMetricsResponseHeader, FormatUsage(&tokencount.Usage{}, modelName, responsePricing, nil))
		}

		// Create a usage handler that will be called when usage is extracted
		usageHandler := func(usage *tokencount.Usage) {
			handlerCalled.Store(true)
			if usage == nil {
				return
			}

			// For streaming responses, set usage on wrapper for trailer
			// (non-streaming sets header directly in the buffering block below)
			if streaming && usageMetricsRequested {
				if wrapper, ok := req.Context().Value(usageWriterKey{}).(*usageMetricsWriter); ok {
					wrapper.SetUsage(usage)
				}
			}

			promptUsageFrom(req.Context()).Record(usage)

			// The websearch parent call is skipped like its billing event:
			// the inner responder call re-enters the proxy and records its own.
			if modelName != websearchModel {
				observeTokenUsage(req.Context(), modelName, streaming, usage)
			}

			// Add billing event
			if billingCollector != nil {
				if modelName == websearchModel {
					// Only emit the per-request websearch fee. Skip the
					// token-based event because the websearch service's
					// responder call goes through the proxy with the
					// user's API key and gets billed there directly.
					emitZeroTokenEvent()
				} else {
					cachedPromptTokens := 0
					if value, ok := usage.CachedPromptTokens(); ok {
						cachedPromptTokens = value
					}
					event := billing.Event{
						Timestamp:          time.Now(),
						UserID:             userID,
						APIKey:             apiKey,
						Model:              modelName,
						PromptTokens:       usage.PromptTokens,
						CachedPromptTokens: cachedPromptTokens,
						CompletionTokens:   usage.CompletionTokens,
						TotalTokens:        usage.TotalTokens,
						RequestID:          requestID,
						ClientRequestID:    billing.ClientRequestID(req.Context()),
						Enclave:            host,
						RequestPath:        requestPath,
						Streaming:          streaming,
						CustomerRequests:   billing.CustomerRequests(req.Context()),
					}
					billingCollector.AddEvent(event)
				}
			}
		}

		// Check if client requested usage stats (from header set in main.go)
		clientRequestedUsage := req.Header.Get("X-Tinfoil-Client-Requested-Usage") == "true"

		// For non-streaming JSON responses with usage metrics requested,
		// buffer the response to extract usage and set header before sending
		if !streaming && usageMetricsRequested && resp.StatusCode == http.StatusOK &&
			strings.Contains(resp.Header.Get("Content-Type"), "application/json") {
			// Buffer the entire response (bounded).
			limited := io.LimitReader(resp.Body, maxUsageMetricsBodyBytes+1)
			bodyBytes, err := io.ReadAll(limited)
			if err != nil {
				log.WithField("reason", classifyProxyError(err)).Error("Failed to read response body for usage extraction")
				return err
			}
			if int64(len(bodyBytes)) > maxUsageMetricsBodyBytes {
				// Too large to hold for the usage header. The usage is still
				// read from the body below, so the request is billed.
				log.WithField("max_bytes", maxUsageMetricsBodyBytes).
					Warn("Usage metrics header skipped: response body exceeds limit")
				resp.Body = withPrefixedBody(bodyBytes, resp.Body)
			} else {
				resp.Body.Close()

				// Extract usage from JSON
				var jsonResp struct {
					Usage *tokencount.Usage `json:"usage"`
				}
				if err := json.Unmarshal(bodyBytes, &jsonResp); err == nil && jsonResp.Usage != nil {
					jsonResp.Usage.Normalize()
					// Call usage handler for billing
					usageHandler(jsonResp.Usage)

					// Set usage header directly on response
					resp.Header.Set(UsageMetricsResponseHeader, FormatUsage(jsonResp.Usage, modelName, responsePricing, nil))
				} else if billingCollector != nil && apiKey != "" {
					emitZeroTokenEvent()
				}

				// Update Content-Length and restore body
				resp.Header.Set("Content-Length", strconv.Itoa(len(bodyBytes)))
				resp.Body = io.NopCloser(bytes.NewReader(bodyBytes))
				return nil
			}
		}

		// A successful stream that ends without usage or an error (e.g.
		// whisper) bills one zero-token event, like the non-streaming
		// responses below.
		var streamWithoutUsageHandler func()
		if resp.StatusCode == http.StatusOK {
			streamWithoutUsageHandler = emitZeroTokenEvent
		}

		// For streaming responses, use the standard token extraction with handler
		// (usage will be set as trailer via the wrapper)
		newBody, _, err := tokencount.ExtractTokensFromResponseWithHandler(resp, modelName, usageHandler, clientRequestedUsage, streamWithoutUsageHandler)
		if err != nil {
			log.Error("Failed to extract tokens from response")
			// Don't fail the request, just log the error
			return nil
		}

		// Replace the response body with our new reader
		resp.Body = newBody

		// For non-streaming successful responses, wrap the body so a billing
		// event is emitted on Close() even when the response has no usage field
		// (e.g. docling, whisper). The billingCloser only fires if the
		// usageHandler was never called, preventing double-billing for models
		// that do include usage.
		if !streaming && billingCollector != nil && apiKey != "" && resp.StatusCode == http.StatusOK {
			resp.Body = &billingCloser{
				ReadCloser:    resp.Body,
				handlerCalled: &handlerCalled,
				emitEvent:     emitZeroTokenEvent,
			}
		}

		if streaming {
			resp.Header.Del("Content-Length")
		}

		return nil
	}

	proxy.ModifyResponse = func(resp *http.Response) error {
		if err := prepareResponse(resp); err != nil {
			return err
		}
		if resp.StatusCode != http.StatusSwitchingProtocols && resp.Body != nil && resp.Body != http.NoBody {
			resp.Body = &proxyResponseBody{ReadCloser: resp.Body, model: modelName, host: host}
		}
		return nil
	}
	return proxy
}

// normalizeUpstreamErrorResponse replaces a backend error response body with
// the OpenAI error envelope in place. Bodies that cannot be normalized are
// reported by status and size only; their content may be derived from the
// request and must not leave the enclave via logs.
func normalizeUpstreamErrorResponse(resp *http.Response, modelName, host string) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxUpstreamErrorBodyBytes+1))
	resp.Body.Close()

	var apiErr *APIError
	switch {
	case err != nil:
		log.WithFields(log.Fields{
			"reason":  classifyProxyError(err),
			"model":   modelName,
			"enclave": host,
			"status":  resp.StatusCode,
		}).Warn("failed to read backend error body")
		apiErr = ErrUpstream.WithStatus(resp.StatusCode)
	case len(body) > MaxUpstreamErrorBodyBytes:
		log.WithFields(log.Fields{
			"model":   modelName,
			"enclave": host,
			"status":  resp.StatusCode,
		}).Warn("backend error body exceeds normalization limit")
		apiErr = ErrUpstream.WithStatus(resp.StatusCode)
	default:
		var recognized bool
		apiErr, recognized = NormalizeUpstreamError(resp.StatusCode, body)
		if !recognized {
			log.WithFields(log.Fields{
				"model":   modelName,
				"enclave": host,
				"status":  resp.StatusCode,
				"bytes":   len(body),
			}).Warn("backend error body is not an OpenAI error object")
		}
	}

	encoded, _ := json.Marshal(apiErr.Envelope())
	resp.Header.Set("Content-Type", "application/json")
	resp.Header.Set("Content-Length", strconv.Itoa(len(encoded)))
	resp.ContentLength = int64(len(encoded))
	resp.Body = io.NopCloser(bytes.NewReader(encoded))
}

// FormatUsage formats token usage for the response header. It is the single
// source of truth for the header format so every path that emits usage
// metrics produces an identical value.
//
// webSearch is nil for requests that never entered the tool runtime. When the
// model invoked web search, web_search_calls is emitted and the session fee
// is folded into cost_usd. Per-call auxiliary services (such as the privacy
// filter) are summed into other_cost_usd, which is also folded into
// cost_usd. cost_usd is omitted whenever any component of the total is
// unknown so a partial figure is never mistaken for the full cost.
func FormatUsage(usage *tokencount.Usage, model string, pricing *ModelPricing, webSearch *WebSearchUsage) string {
	formatted := "prompt=" + strconv.Itoa(usage.PromptTokens) +
		",completion=" + strconv.Itoa(usage.CompletionTokens) +
		",total=" + strconv.Itoa(usage.TotalTokens)

	if cachedPromptTokens, ok := usage.CachedPromptTokens(); ok {
		uncachedPromptTokens := max(0, usage.PromptTokens-cachedPromptTokens)
		formatted += ",cached_prompt_tokens=" + strconv.Itoa(cachedPromptTokens) +
			",uncached_prompt_tokens=" + strconv.Itoa(uncachedPromptTokens)
	}

	if model != "" {
		formatted += ",model=" + model
	}
	if webSearch.billed() {
		formatted += ",web_search_calls=" + strconv.Itoa(webSearch.Calls)
	}
	if webSearch.otherBilled() && webSearch.costKnown() {
		formatted += ",other_cost_usd=" + formatNanosUSD(webSearch.otherCostNanos())
	}
	if pricing != nil && webSearch.costKnown() {
		formatted += ",cost_usd=" + formatNanosUSD(requestCostNanos(usage, *pricing)+webSearch.costNanos()+webSearch.otherCostNanos())
	}

	return formatted
}

func addTrailerHeader(h http.Header, name string) {
	canonical := textproto.CanonicalMIMEHeaderKey(name)
	if canonical == "" {
		return
	}

	existing := h.Values("Trailer")
	seen := make(map[string]bool, len(existing)+1)
	var trailers []string
	for _, value := range existing {
		for _, part := range strings.Split(value, ",") {
			trailer := textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(part))
			if trailer == "" {
				continue
			}
			if !seen[trailer] {
				seen[trailer] = true
				trailers = append(trailers, trailer)
			}
		}
	}

	if !seen[canonical] {
		trailers = append(trailers, canonical)
	}

	if len(trailers) == 0 {
		return
	}

	h.Set("Trailer", strings.Join(trailers, ", "))
}

type prefixedReadCloser struct {
	io.Reader
	closer io.Closer
}

func (p *prefixedReadCloser) Close() error {
	return p.closer.Close()
}

func withPrefixedBody(prefix []byte, body io.ReadCloser) io.ReadCloser {
	if len(prefix) == 0 {
		return body
	}
	return &prefixedReadCloser{
		Reader: io.MultiReader(bytes.NewReader(prefix), body),
		closer: body,
	}
}
