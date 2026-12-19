package manager

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// RequestsRejectedTotal tracks the total number of requests rejected due to overload
	RequestsRejectedTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_requests_rejected_total",
			Help: "Total number of requests rejected due to backend overload",
		},
		[]string{"model"},
	)

	// ModelUnavailableTotal counts 503s sent when no replica is selectable,
	// which the proxy counters never see.
	ModelUnavailableTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_model_unavailable_total",
			Help: "Total number of requests rejected because no replica of the model was available",
		},
		[]string{"model"},
	)

	// RetryAfterSeconds tracks the distribution of Retry-After values returned to clients
	RetryAfterSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "router_retry_after_seconds",
			Help:    "Distribution of Retry-After values returned to clients (in seconds)",
			Buckets: []float64{10, 30, 60, 120, 300, 600}, // 10s, 30s, 1m, 2m, 5m, 10m
		},
		[]string{"model"},
	)

	// TTFTSeconds tracks time from backend dispatch to the first response
	// body byte, split by caller priority class. The first byte is usually
	// an SSE control frame (e.g. response.created), not a generated token,
	// so this understates real first-token latency — dashboards should use
	// FirstTokenSeconds; this series is kept for continuity.
	TTFTSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "router_ttft_seconds",
			Help:    "Time to first response body byte for streaming requests (first byte, not first token; see router_first_token_seconds)",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 3, 5, 7.5, 10, 15, 30, 60},
		},
		[]string{"model", "priority"},
	)

	// ReplicaTTFTSeconds mirrors TTFTSeconds with the selected enclave and
	// landing pool attached. It intentionally keeps the same dispatch-scoped
	// first-response-write semantics so the aggregate and per-replica views
	// remain directly comparable.
	ReplicaTTFTSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "router_replica_ttft_seconds",
			Help:    "Time to first response body byte for streaming requests, by selected enclave and landing pool",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 3, 5, 7.5, 10, 15, 30, 60},
		},
		[]string{"model", "enclave", "pool", "priority"},
	)

	// FirstTokenSeconds tracks time from request arrival at the router to
	// the first generated token written to the client. SSE control frames
	// (response.created, role-only deltas, pings) do not stop the clock;
	// only an event carrying generated output does. Requests that end
	// before producing one are counted in NoFirstTokenTotal instead, so
	// this histogram only ever contains real token latencies. Requests
	// served by the router's tool loop carry the "tool-runtime" sentinel
	// in enclave and pool: the loop may touch several replicas before the
	// first client-visible token, so no single value would be truthful.
	FirstTokenSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "router_first_token_seconds",
			Help:    "Time from request arrival at the router to the first generated (non-control) streamed token sent to the client",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 3, 5, 7.5, 10, 15, 30, 60, 120},
		},
		[]string{"model", "enclave", "pool", "priority"},
	)

	// FirstTokenByPromptSeconds is FirstTokenSeconds by uncached prompt size,
	// observed at request end; unfinished and tool-loop streams are "unknown".
	FirstTokenByPromptSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "router_first_token_by_prompt_seconds",
			Help:    "Time from request arrival at the router to the first generated streamed token, by uncached prompt-token class",
			Buckets: []float64{0.1, 0.25, 0.5, 0.75, 1, 1.5, 2, 3, 4, 5, 7.5, 10, 15, 20, 30, 45, 60, 120},
		},
		[]string{"model", "pool", "priority", "prompt_class"},
	)

	// NoFirstTokenTotal counts streaming requests that ended before a first
	// generated token was sent. Reasons: canceled (client disconnected),
	// timeout (request deadline expired), error (HTTP error response,
	// in-stream error event, or mid-stream abort), no_output (stream
	// finished cleanly without generated output).
	NoFirstTokenTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_no_first_token_total",
			Help: "Streaming requests that ended before the first generated token was sent, by reason",
		},
		[]string{"model", "enclave", "pool", "priority", "reason"},
	)

	// InterTokenSeconds tracks gaps between streamed response chunks,
	// split by caller priority class for SLA tracking
	InterTokenSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "router_inter_token_seconds",
			Help:    "Gap between streamed response body chunks",
			Buckets: []float64{0.005, 0.01, 0.015, 0.02, 0.025, 0.03, 0.04, 0.05, 0.075, 0.1, 0.15, 0.25, 0.5, 1},
		},
		[]string{"model", "priority"},
	)

	// BackendQueueDepth tracks the current queue depth at each backend enclave
	BackendQueueDepth = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "router_backend_queue_depth",
			Help: "Current number of requests waiting in the backend queue",
		},
		[]string{"model", "enclave"},
	)

	BackendRunningRequests = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "router_backend_running_requests",
			Help: "Current number of requests running in the backend engine",
		},
		[]string{"model", "enclave"},
	)

	// BackendOverloaded tracks whether a backend is currently in overload state (1=overloaded, 0=healthy)
	BackendOverloaded = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "router_backend_overloaded",
			Help: "Whether the backend is currently overloaded (1=overloaded, 0=healthy)",
		},
		[]string{"model", "enclave"},
	)

	// OverloadEventsTotal tracks the total number of times a backend entered overload state
	OverloadEventsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_overload_events_total",
			Help: "Total number of times a backend entered overload state",
		},
		[]string{"model", "enclave"},
	)

	// RecoveryEventsTotal tracks the total number of times a backend recovered from overload
	RecoveryEventsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_recovery_events_total",
			Help: "Total number of times a backend recovered from overload state",
		},
		[]string{"model", "enclave"},
	)

	// RateLimitDemotionsTotal tracks requests deprioritized due to token rate limits
	RateLimitDemotionsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_ratelimit_demotions_total",
			Help: "Total number of requests sent with lower vLLM priority due to token rate limits",
		},
		[]string{"model"},
	)

	// RateLimitRejectionsTotal tracks requests rejected due to hard per-key rate limits
	RateLimitRejectionsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_ratelimit_rejections_total",
			Help: "Total number of requests rejected with 429 due to hard per-key rate limits",
		},
		[]string{"model"},
	)

	RateLimitRejectionsByReasonTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_ratelimit_rejections_by_reason_total",
			Help: "Control-plane quota rejections by model and validated reason (requests or tokens)",
		},
		[]string{"model", "reason"},
	)

	// AutoRouteDecisionsTotal tracks which model and effort model "auto" resolved to
	AutoRouteDecisionsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_auto_route_decisions_total",
			Help: "Total number of auto-routed requests by resolved model and reasoning effort",
		},
		[]string{"model", "effort"},
	)

	// AutoRouteFallbacksTotal tracks auto-routed requests that skipped a better-fitting model because it had no healthy enclave
	AutoRouteFallbacksTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_auto_route_fallbacks_total",
			Help: "Total number of auto-routed requests served by a lower-ranked model because the best fit was unhealthy",
		},
		[]string{"model"},
	)

	// PriorityAssignmentsTotal tracks requests assigned configured vLLM priority
	PriorityAssignmentsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_priority_assignments_total",
			Help: "Total number of requests sent with configured vLLM priority",
		},
		[]string{"model"},
	)

	// PriorityOverloadAdmitsTotal tracks configured-priority requests admitted while all backends reported overload
	PriorityOverloadAdmitsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_priority_overload_admits_total",
			Help: "Total number of configured-priority requests admitted despite backend overload",
		},
		[]string{"model"},
	)

	// ReservedPoolServesTotal tracks serves on models with reservations by
	// landing pool: reserved, spilled (reserved org overflowing to shared),
	// or shared.
	ReservedPoolServesTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_reserved_pool_serves_total",
			Help: "Total serves on models with enclave reservations, by landing pool (reserved, spilled, shared)",
		},
		[]string{"model", "pool"},
	)

	// ReservedPoolSize publishes each model's effective reserved-host count
	// from config, so dashboards don't have to mirror the reservation by
	// hand. Counts only reserved hosts that exist in the configured
	// hostnames, matching what routing actually uses.
	ReservedPoolSize = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "router_reserved_pool_size",
			Help: "Configured reserved enclaves per model (0 when the model has no reservations)",
		},
		[]string{"model"},
	)

	// ReservedEnclave names each reserved host so engine-side series, which
	// carry only the host, can be split into reserved and public traffic.
	ReservedEnclave = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "router_reserved_enclave",
			Help: "Constant 1 for each configured reserved enclave of a model",
		},
		[]string{"model", "enclave"},
	)

	// CacheSaltInjectionsTotal tracks requests injected with a derived cache_salt
	CacheSaltInjectionsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_cache_salt_injections_total",
			Help: "Total number of requests injected with a derived cache_salt, labeled by derivation mode (tenant or user)",
		},
		[]string{"model", "mode"},
	)

	// RouteContextLookupFailuresTotal tracks failed route-context lookups to the control plane
	RouteContextLookupFailuresTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_route_context_lookup_failures_total",
			Help: "Total number of failed route-context lookups to the control plane",
		},
		[]string{"model", "reason"},
	)

	// CircuitBreakerState tracks the current state of each enclave's circuit breaker (0=closed, 1=open, 2=half-open)
	CircuitBreakerState = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "router_circuit_breaker_state",
			Help: "Current circuit breaker state (0=closed/healthy, 1=open/unhealthy, 2=half-open/probing)",
		},
		[]string{"model", "enclave"},
	)

	// ProxySuccessTotal tracks successful proxy responses per enclave
	ProxySuccessTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_proxy_success_total",
			Help: "Total number of successful proxy responses (status < 500)",
		},
		[]string{"model", "enclave"},
	)

	// ProxyFailureTotal tracks failed proxy responses and transport errors per enclave.
	// The "reason" label classifies the failure: timeout, tls_mismatch, connection_refused,
	// connection_reset, dns_error, tls_error, transport_error, http_<status>, or
	// canceled_after_slow. These are all inputs to the circuit breaker.
	// canceled_after_slow is the one cancellation that counts: headers never
	// arrived within responseHeaderTimeout, then the client gave up. Ordinary
	// cancellations stay on ClientCancellationsTotal only; slow-header
	// observations stay on SlowHeadersTotal and do not trip by themselves.
	ProxyFailureTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_proxy_failure_total",
			Help: "Total number of failed proxy responses (status >= 500, transport error, or cancel after slow headers)",
		},
		[]string{"model", "enclave", "reason"},
	)

	// ClientCancellationsTotal tracks requests that ended because the client
	// disconnected or aborted. Incremented for every cancel, including those
	// that also record canceled_after_slow on ProxyFailureTotal. Impatient
	// cancels (headers timeout not yet fired) do not trip the breaker.
	ClientCancellationsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_client_cancellations_total",
			Help: "Total number of requests that ended because the client disconnected or aborted",
		},
		[]string{"model", "enclave"},
	)

	// SlowHeadersTotal tracks requests where response headers took longer than
	// responseHeaderTimeout to arrive. Observed passively while the request is
	// still in flight; its terminal outcome is counted separately in
	// ProxySuccessTotal or ProxyFailureTotal. Does not trip the breaker
	// by itself — only a later canceled_after_slow does.
	SlowHeadersTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_slow_headers_total",
			Help: "Total number of requests where response headers took longer than responseHeaderTimeout to arrive",
		},
		[]string{"model", "enclave"},
	)

	// RequestDurationSeconds tracks end-to-end request duration at the
	// router, from arrival to the last byte written. Unlike the TTFT and
	// first-token histograms this covers non-streaming requests too, so
	// e2e latency budgets (e.g. a caller's client-side timeout) can be
	// evaluated per pool and priority for every request mode. Streaming
	// outcomes classify the response status via the latency writer;
	// non-streaming requests are observed without a writer wrapper, so
	// their outcome is context/abort state only — never http_4xx, and a
	// relayed backend error status lands in "ok".
	RequestDurationSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "router_request_duration_seconds",
			Help:    "End-to-end request duration at the router from arrival to last byte written, by pool, priority, stream mode, and outcome (status-classified only for streaming)",
			Buckets: []float64{0.25, 0.5, 1, 2, 5, 7.5, 10, 15, 20, 30, 45, 60, 120, 300, 600},
		},
		[]string{"model", "pool", "priority", "stream", "outcome"},
	)

	// RequestPromptTokens and RequestCompletionTokens record per-request
	// token counts from response usage. Engine-side token histograms carry
	// no pool, priority, or stream labels, so they cannot split a model's
	// traffic by caller class or request mode. Requests whose responses
	// report no usage are not observed.
	RequestPromptTokens = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "router_request_prompt_tokens",
			Help:    "Prompt tokens per request from response usage, by pool, priority, and stream mode",
			Buckets: []float64{1, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 25000, 50000, 100000, 250000},
		},
		[]string{"model", "pool", "priority", "stream"},
	)

	RequestCompletionTokens = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "router_request_completion_tokens",
			Help:    "Completion tokens per request from response usage, by pool, priority, and stream mode",
			Buckets: []float64{1, 10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 25000},
		},
		[]string{"model", "pool", "priority", "stream"},
	)

	// RequestCachedPromptTokensTotal accumulates the cached share of prompt
	// tokens from response usage; RequestPromptTokens' _sum minus this is
	// the recomputed-prefill volume per pool, priority, and stream mode.
	// Usage without cached-token details counts as fully uncached.
	RequestCachedPromptTokensTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_request_cached_prompt_tokens_total",
			Help: "Cached prompt tokens from response usage, by pool, priority, and stream mode",
		},
		[]string{"model", "pool", "priority", "stream"},
	)

	// DispatchSeconds tracks time from request arrival at the router to
	// backend dispatch: body handling, route-context lookup, rate-limit
	// checks, and replica selection. This span is otherwise only buried
	// inside FirstTokenSeconds, so a slow control-plane lookup would be
	// indistinguishable from a slow backend.
	DispatchSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "router_dispatch_seconds",
			Help:    "Time from request arrival at the router to backend dispatch (parsing, route-context lookup, rate limiting, replica selection)",
			Buckets: []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
		},
		[]string{"model"},
	)

	// BackendInflight mirrors each enclave's live in-flight request count —
	// the signal least-loaded selection already uses. Series are not
	// deleted at enclave shutdown: every increment is paired with exactly
	// one decrement, so a retired enclave's series drains to zero.
	BackendInflight = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "router_backend_inflight",
			Help: "Requests currently in flight to each backend enclave, including internal dispatches",
		},
		[]string{"model", "enclave"},
	)

	// OverloadFailOpenTotal counts requests admitted to an enclave whose
	// overload sample was stale. A sustained rate means overload
	// protection is effectively off for that enclave.
	OverloadFailOpenTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_overload_failopen_total",
			Help: "Requests admitted because the enclave's overload sample was missing or stale (guard failed open)",
		},
		[]string{"model", "enclave"},
	)

	// BackendPendingPromptTokens is the prompt tokens that an enclave of a
	// model placed by prompt work has still to compute: its engine's figure
	// at the last poll with what the router forwarded to it since. An
	// enclave without a fresh figure has no series.
	BackendPendingPromptTokens = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "router_backend_pending_prompt_tokens",
			Help: "Prompt tokens the backend has still to compute, as its engine last reported them plus what the router forwarded since, for models placed by prompt work",
		},
		[]string{"model", "enclave"},
	)

	// BackendPromptWorkReported tells whether BackendPendingPromptTokens has
	// a figure for the enclave. While it is 0 for an enclave, the requests
	// that could go to it are placed as without prompt work.
	BackendPromptWorkReported = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "router_backend_prompt_work_reported",
			Help: "Whether the backend's engine reports its pending prompt tokens in a fresh sample (1) or not (0), for models placed by prompt work",
		},
		[]string{"model", "enclave"},
	)

	// PromptWorkPlacementsTotal counts the requests of models placed by
	// prompt work as they are sent to an enclave. size is heavy for a
	// request with a large prompt to compute wherever it goes, light for any
	// other. outcome is kept when prompt work places the request on the
	// enclave that selection chose, moved when one with less prompt work
	// took it, would_move when it places the request on one with less
	// prompt work while the request stays where selection sent it, and
	// stale or unreported when it was not weighed because an enclave it
	// could go to had no fresh sample or an engine that reports no figure.
	// A request that goes to an enclave as its recovery probe or as the
	// last resort is not placed, and not counted.
	PromptWorkPlacementsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "router_prompt_work_placements_total",
			Help: "Requests of models placed by prompt work, by size (heavy, light) and outcome (kept, moved, would_move, stale, unreported)",
		},
		[]string{"model", "size", "outcome"},
	)
)
