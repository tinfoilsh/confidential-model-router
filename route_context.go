package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/tinfoilsh/confidential-model-router/manager"
	"golang.org/x/sync/singleflight"
)

const (
	routeContextPath          = "/api/shim/route-context"
	routeContextLookupTimeout = 500 * time.Millisecond
	routeContextResponseLimit = 64 << 10
	routeContextMaxRefreshes  = 256
	routeMetadataRefreshTTL   = time.Minute
	demotedPriority           = 1
	agentPlanPriority         = demotedPriority + 1
	agentPlan                 = "agent_plan"
	legacyAgentPlan           = "max"
	decisionAllowed           = "allowed"
	decisionDemote            = "demote"
	decisionRejected          = "rejected"
	rateReasonRequests        = "requests"
	rateReasonTokens          = "tokens"
)

type routeContextClient struct {
	endpoint     string
	httpClient   *http.Client
	cache        routeContextCache
	refreshSlots chan struct{}
	refreshes    sync.WaitGroup
	sequence     atomic.Uint64
	metadata     singleflight.Group
}

type routeContextRequest struct {
	APIKey string `json:"api_key"`
	Model  string `json:"model,omitempty"`
}

// routeContext carries two independent grants from the control plane: Priority
// (the organization skips queueing: injected vLLM priority and admission
// through backend overload) and RateLimit (the quota decision). Neither
// implies the other; a rejected decision wins regardless of Priority.
type routeContext struct {
	Priority  *int            `json:"priority,omitempty"`
	OrgID     string          `json:"org_id,omitempty"`
	UserID    string          `json:"user_id,omitempty"`
	RateLimit *routeRateLimit `json:"rate_limit,omitempty"`

	// Usage a Max plan includes, as the token's own claims state it. It
	// queues last and never skips the queue, whatever Priority grants.
	includedAgentPlan bool

	// Failed metadata lookups must not replace a cached identity with an empty one.
	unavailable bool
	refreshedAt time.Time
}

func (r routeContext) caller() manager.Caller {
	return manager.Caller{OrgID: r.OrgID, UserID: r.UserID}
}

type routeRateLimit struct {
	Decision          string      `json:"decision"`
	Reason            string      `json:"reason,omitempty"`
	RetryAfterSeconds *int64      `json:"retry_after_seconds"`
	Requests          *routeQuota `json:"requests,omitempty"`
	Tokens            *routeQuota `json:"tokens,omitempty"`
	observedAt        time.Time
}

type routeQuota struct {
	Limit *int64 `json:"limit"`
	Used  *int64 `json:"used"`
}

func (q *routeQuota) valid() bool {
	return q == nil || (q.Limit != nil && q.Used != nil && *q.Limit >= 0 && *q.Used >= 0)
}

// valid enforces the decision contract documented in the control plane's
// docs/model-rate-limits.md. Anything else is treated as a lookup outage.
func (r *routeRateLimit) valid() bool {
	if r == nil || r.RetryAfterSeconds == nil || *r.RetryAfterSeconds < 0 || !r.Requests.valid() || !r.Tokens.valid() {
		return false
	}
	if r.Reason != "" && r.Reason != rateReasonRequests && r.Reason != rateReasonTokens {
		return false
	}
	switch r.Decision {
	case decisionAllowed:
		return r.Reason == ""
	case decisionDemote:
		return r.Reason == rateReasonRequests
	case decisionRejected:
		return r.Reason != "" && *r.RetryAfterSeconds > 0
	default:
		return false
	}
}

type routeContextError struct {
	apiError   *manager.APIError
	retryAfter string
}

func (e *routeContextError) Error() string { return e.apiError.Error() }

func (e *routeContextError) write(w http.ResponseWriter) {
	if e.retryAfter != "" {
		w.Header().Set("Retry-After", e.retryAfter)
	}
	writeError(w, e.apiError)
}

// routeContextUnavailable records a lookup the control plane did not answer.
// Inference keeps its cached context; metadata falls back to an empty context.
// Authentication happens again at the enclave. The counter and log line make
// the degradation visible without turning an outage into an inference outage.
func routeContextUnavailable(model, reason string) routeContext {
	manager.RouteContextLookupFailuresTotal.WithLabelValues(model, reason).Inc()
	log.WithFields(log.Fields{"model": model, "reason": reason}).Debug("route-context lookup unavailable")
	return routeContext{unavailable: true}
}

func newRouteContextClient(controlPlaneURL string) *routeContextClient {
	return &routeContextClient{
		endpoint:     strings.TrimRight(controlPlaneURL, "/") + routeContextPath,
		httpClient:   &http.Client{Transport: http.DefaultTransport},
		cache:        routeContextCache{maxBytes: routeContextCacheMaxBytes},
		refreshSlots: make(chan struct{}, routeContextMaxRefreshes),
	}
}

// Lookup applies cached quota admission to one external inference request. JWT shape
// classification skips only this quota lookup, not authentication: downstream
// model and tool shims must verify the credential before serving inference.
// A cache miss admits with an empty context. Every request attempts a bounded
// background refresh, including cached rejections, so recovered callers can
// resume. Unavailable lookups leave the cached verdict unchanged.
func (c *routeContextClient) Lookup(ctx context.Context, apiKey, model string) (routeContext, *routeContextError) {
	if apiKey == "" {
		return routeContext{}, &routeContextError{apiError: &manager.ErrMissingAPIKey}
	}
	if model == "" {
		return routeContext{}, &routeContextError{apiError: manager.ErrInvalidRequest.WithParam("model").WithMessage(manager.ErrMsgMissingParam, "model")}
	}
	if claims := accessTokenClaims(apiKey); claims.Sub != "" {
		return routeContext{includedAgentPlan: claims.includedAgentPlan()}, nil
	}
	if c == nil {
		return routeContextUnavailable(model, "configuration"), nil
	}
	key := routeContextKey(apiKey, model)
	resolved, err := c.cache.get(key)
	c.refresh(ctx, apiKey, model, key)
	if err != nil {
		return routeContext{}, err
	}
	if resolved.RateLimit == nil {
		// Cold entries carry no decision until a refresh succeeds.
		return resolved, nil
	}
	return resolved, applyRateDecision(model, resolved.RateLimit)
}

func (c *routeContextClient) refresh(ctx context.Context, apiKey, model string, key routeContextCacheKey) {
	select {
	case c.refreshSlots <- struct{}{}:
	default:
		routeContextUnavailable(model, "busy")
		return
	}
	sequence := c.sequence.Add(1)
	ctx = context.WithoutCancel(ctx)
	c.refreshes.Go(func() {
		defer func() { <-c.refreshSlots }()
		resolved, err := c.fetch(ctx, apiKey, model)
		if err != nil || resolved.RateLimit != nil {
			resolved.refreshedAt = time.Now()
			c.cache.put(key, resolved, err, sequence)
			if err == nil {
				resolved.RateLimit = nil
				c.cache.put(routeContextKey(apiKey, ""), resolved, nil, sequence)
			}
		}
	})
}

// Metadata deliberately omits model: token counting must never consume an
// inference admission, including when metadata resolution fails.
func (c *routeContextClient) Metadata(ctx context.Context, apiKey string) (routeContext, *routeContextError) {
	if c == nil || apiKey == "" || jwtSubject(apiKey) != "" {
		return c.fetch(ctx, apiKey, "")
	}
	key := routeContextKey(apiKey, "")
	cached, _ := c.cache.get(key)
	if time.Since(cached.refreshedAt) < routeMetadataRefreshTTL {
		return cached, nil
	}
	result := c.metadata.DoChan(string(key.credential[:]), func() (any, error) {
		resolved, _ := c.cache.get(key)
		if time.Since(resolved.refreshedAt) >= routeMetadataRefreshTTL {
			select {
			case c.refreshSlots <- struct{}{}:
				defer func() { <-c.refreshSlots }()
			default:
				return routeContextUnavailable("", "busy"), nil
			}
			sequence := c.sequence.Add(1)
			previous := resolved
			fetched, err := c.fetch(context.WithoutCancel(ctx), apiKey, "")
			if err != nil {
				// Discard the old identity without retaining the denial or
				// overwriting a newer successful lookup.
				c.cache.put(key, routeContext{}, nil, sequence)
				return nil, err
			}
			resolved = fetched
			if resolved.unavailable && !previous.refreshedAt.IsZero() {
				resolved = previous
			}
			if !resolved.unavailable {
				resolved.refreshedAt = time.Now()
				resolved.RateLimit = nil
				c.cache.put(key, resolved, nil, sequence)
			}
		}
		return resolved, nil
	})
	// Stale metadata stays usable while a single bounded refresh runs. Normal
	// successful admissions refresh it; their denials can be model-specific.
	if !cached.refreshedAt.IsZero() {
		return cached, nil
	}
	select {
	case <-ctx.Done():
		return routeContextUnavailable("", "canceled"), nil
	case fetched := <-result:
		if current, err := c.cache.get(key); !current.refreshedAt.IsZero() {
			return current, err
		}
		if fetched.Err != nil {
			return routeContext{}, fetched.Err.(*routeContextError)
		}
		return fetched.Val.(routeContext), nil
	}
}

// fetch performs one uncached, non-replayable call and validates the response
// shape. It does not act on the decision; Lookup does. Only credential
// denials are returned as errors; anything that prevents a decision from
// being read yields an empty context.
func (c *routeContextClient) fetch(ctx context.Context, apiKey, model string) (routeContext, *routeContextError) {
	if jwtSubject(apiKey) != "" {
		return routeContext{}, nil
	}
	if apiKey == "" {
		return routeContext{}, &routeContextError{apiError: &manager.ErrMissingAPIKey}
	}
	if c == nil || c.endpoint == "" || c.httpClient == nil {
		return routeContextUnavailable(model, "configuration"), nil
	}
	body, err := json.Marshal(routeContextRequest{APIKey: apiKey, Model: model})
	if err != nil {
		return routeContextUnavailable(model, "marshal"), nil
	}
	reqCtx, cancel := context.WithTimeout(ctx, routeContextLookupTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return routeContextUnavailable(model, "request"), nil
	}
	// Admission is not replayable, even after a connection failure or redirect.
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	client := *c.httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	startedAt := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return routeContextUnavailable(model, "transport"), nil
	}
	defer resp.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, routeContextResponseLimit+1))
	if readErr != nil || len(data) > routeContextResponseLimit {
		data = nil
	}
	if denial := credentialDenial(resp, data); denial != nil {
		return routeContext{}, denial
	}
	if resp.StatusCode != http.StatusOK {
		return routeContextUnavailable(model, fmt.Sprintf("http_%d", resp.StatusCode)), nil
	}
	var resolved routeContext
	if data == nil || json.Unmarshal(data, &resolved) != nil {
		return routeContextUnavailable(model, "decode"), nil
	}
	if model != "" && !resolved.RateLimit.valid() {
		return routeContextUnavailable(model, "decision"), nil
	}
	if model != "" {
		// Anchor the countdown before the lookup so response latency cannot extend a rejection.
		resolved.RateLimit.observedAt = startedAt
	}
	return resolved, nil
}

// credentialDenial translates the control plane's credential, payment, and
// per-key quota verdicts. These are answers about the caller, not outages, so
// they keep their status. Only recognized OpenAI-shaped bodies are forwarded;
// the control plane's private error text is otherwise replaced with the
// status text. Per-key quota exhaustion carries Retry-After only when the
// control plane sent a well-formed one, since a lifetime cap has no reset.
func credentialDenial(resp *http.Response, data []byte) *routeContextError {
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusPaymentRequired, http.StatusTooManyRequests:
	default:
		return nil
	}
	quota := resp.StatusCode == http.StatusTooManyRequests
	apiErr := manager.ErrInvalidRequest.WithStatus(resp.StatusCode).WithMessage("%s", http.StatusText(resp.StatusCode))
	if quota {
		apiErr = manager.ErrRateLimited.WithMessage("%s", http.StatusText(resp.StatusCode))
	}
	if data != nil {
		if normalized, ok := manager.NormalizeUpstreamError(resp.StatusCode, data); ok {
			apiErr = normalized
		} else if !quota {
			var payload struct {
				Error string `json:"error"`
			}
			if json.Unmarshal(data, &payload) == nil && payload.Error != "" {
				apiErr = apiErr.WithMessage("%s", payload.Error)
			}
		}
	}
	denial := &routeContextError{apiError: apiErr}
	if quota {
		denial.retryAfter = manager.RetryAfterFromHeader(resp.Header)
	}
	return denial
}

// applyRateDecision turns a validated shared-quota rejection into the client
// response. Demotion is applied later, when the body is rewritten.
func applyRateDecision(model string, decision *routeRateLimit) *routeContextError {
	if decision.Decision != decisionRejected {
		return nil
	}
	retry := *decision.RetryAfterSeconds
	message := manager.ErrMsgRateLimited
	if decision.Reason == rateReasonTokens {
		message = manager.ErrMsgTokenRateLimited
	}
	manager.RateLimitRejectionsTotal.WithLabelValues(model).Inc()
	manager.RateLimitRejectionsByReasonTotal.WithLabelValues(model, decision.Reason).Inc()
	return &routeContextError{
		apiError:   manager.ErrRateLimited.WithMessage(message, retry),
		retryAfter: strconv.FormatInt(retry, 10),
	}
}

// skipsQueue reports whether the control plane configured a priority for the
// caller. Only the priority field carries that grant; the quota decision
// never does.
func (r routeContext) skipsQueue() bool {
	return !r.includedAgentPlan && r.Priority != nil
}

// priorityPaths are the endpoints whose engine request schema accepts a
// vLLM priority field.
var priorityPaths = map[string]bool{
	"/v1/chat/completions": true,
	"/v1/completions":      true,
	"/v1/responses":        true,
}

// applyPriority owns the request's priority on endpoints whose schema accepts
// a vLLM priority field: client-supplied values are always stripped, then the
// configured organization priority or a demotion is injected. A configured
// priority wins over demotion because the organization asked to skip the
// queue; hard limits still reject before this point. The priority is written
// to the body and to the X-Tinfoil-Priority header: a model server reads one
// or the other.
func (r routeContext) applyPriority(header http.Header, body map[string]any, path, model string) {
	header.Del(manager.PriorityRequestHeader)
	delete(body, "priority")
	if !priorityPaths[path] || body == nil {
		return
	}
	priority := 0
	if r.includedAgentPlan {
		priority = agentPlanPriority
	} else if r.Priority != nil {
		priority = *r.Priority
		manager.PriorityAssignmentsTotal.WithLabelValues(model).Inc()
	} else if r.RateLimit != nil && r.RateLimit.Decision == decisionDemote {
		priority = demotedPriority
		manager.RateLimitDemotionsTotal.WithLabelValues(model).Inc()
	} else {
		return
	}
	body["priority"] = priority
	header.Set(manager.PriorityRequestHeader, strconv.Itoa(priority))
}
