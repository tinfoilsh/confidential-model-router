package manager

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	log "github.com/sirupsen/logrus"

	"github.com/tinfoilsh/confidential-model-router/config"
)

// vLLM updates its queue-depth gauge every engine step (tens of ms), so a
// 1s poll reads fresh data each time. A scrape that outlives the interval
// blocks the loop and the ticker coalesces missed ticks, so a slow backend
// is polled at scrape-duration cadence rather than piling up requests.
const defaultMetricsPollInterval = time.Second

const (
	waitingMetricName = "vllm:num_requests_waiting"
	runningMetricName = "vllm:num_requests_running"
	// pendingMetricName is the prompt tokens an engine has still to compute,
	// in one series for its running requests and one for its queued ones.
	pendingMetricName = "vllm:remaining_uncached_prefill_tokens"
	// prefillTokensMetricName and prefillSecondsMetricName are histograms
	// over an engine's finished requests: the prompt tokens each one had to
	// compute and the time its prefill took. Their sums give the engine's
	// prefill speed since it started.
	prefillTokensMetricName  = "vllm:request_prefill_kv_computed_tokens"
	prefillSecondsMetricName = "vllm:request_prefill_time_seconds"
)

// minSpeedPrefillTokens is the prompt tokens a backend's engines must have
// computed before their speed counts: a few requests say little about a
// replica.
const minSpeedPrefillTokens = 1_000_000

type requestCounts struct {
	waiting, running       float64
	hasWaiting, hasRunning bool
	// pending sums the series of pendingMetricName; hasPending is false when
	// the engine exports none or one of them is not a valid count.
	pending    float64
	hasPending bool
	// prefillTokens and prefillSeconds sum prefillTokensMetricName and
	// prefillSecondsMetricName over the backend's engines; hasPrefill is
	// false when either is missing or not a valid sum.
	prefillTokens, prefillSeconds float64
	hasPrefill                    bool
}

// prefillSpeed is the prompt tokens a second the backend's engines have
// computed while prefilling since they started, zero while they have done
// too little to tell.
func (s requestCounts) prefillSpeed() float64 {
	if !s.hasPrefill || s.prefillTokens < minSpeedPrefillTokens || s.prefillSeconds <= 0 {
		return 0
	}
	return s.prefillTokens / s.prefillSeconds
}

func (s requestCounts) supports(cfg *config.OverloadConfig) bool {
	return cfg.Enabled() && s.hasWaiting &&
		(cfg.SoftMaxRequestsRunning <= 0 || s.hasRunning)
}

// pollAPIKey, when set, is sent as a bearer token on backend /metrics
// scrapes (enclaves require an admin key). Stored atomically so startup
// wiring can't race a running poller.
var pollAPIKey atomic.Value // string

// SetMetricsPollAPIKey installs the credential for backend /metrics polls.
func SetMetricsPollAPIKey(key string) {
	pollAPIKey.Store(key)
}

// enclaveMetrics polls backend metrics and logs queue depth for observability.
type enclaveMetrics struct {
	host  string
	model string

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup

	client *http.Client

	stateMu         sync.RWMutex
	nativePolicy    *config.OverloadConfig
	requiresRunning bool
	latestCounts    requestCounts
	latestCollected time.Time
	queueOverloads  map[queueMarks]bool
	// charged sums the prompts of this router's requests that the backend's
	// figure may not show yet, by how many of the polls that polls counts
	// have completed since they were charged (see chargePrompt).
	charged [chargePolls]int64
	polls   uint64
	// dispatchedSinceSample is this router's dispatches to the backend less
	// its releases since the latest sample was asked for (see
	// requestsInFlight).
	dispatchedSinceSample atomic.Int64
	// dispatchedBeforePoll is dispatchedSinceSample as the poll in flight
	// asked for its sample, which holds none of the later dispatches;
	// polling tells that a poll set it.
	dispatchedBeforePoll int64
	polling              bool
}

// chargePolls is how many completed polls of a backend a prompt's charge
// lasts at most. At the poll interval they must cover the upload of a large
// body to the backend and the work the backend does before its engine queues
// the request: no poll can show the request before that.
const chargePolls = 4

type queueMarks struct{ trip, clear int }

func (q queueMarks) overloaded(waiting float64, previous bool) bool {
	if waiting >= float64(q.trip) {
		return true
	}
	return previous && waiting > float64(q.clear)
}

func newEnclaveMetrics(host, model string) *enclaveMetrics {
	return &enclaveMetrics{
		host:  host,
		model: model,
		client: &http.Client{
			Timeout: 5 * time.Second,
		},
	}
}

func (m *enclaveMetrics) setPolicies(native *config.OverloadConfig, policies []*config.OverloadConfig) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancel != nil {
		m.cancel()
		m.wg.Wait()
		m.cancel = nil
	}
	if !m.configurePolicies(native, policies) {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.wg.Add(1)
	log.WithFields(log.Fields{"model": m.model, "enclave": m.host}).Info("starting vLLM metrics polling")
	go m.run(ctx, defaultMetricsPollInterval)
}

// configurePolicies retains recovery state only for configured queue marks.
// The native policy selects the backend's telemetry; routing uses the caller's
// policy against this same state, including when the caller spills to shared.
func (m *enclaveMetrics) configurePolicies(native *config.OverloadConfig, policies []*config.OverloadConfig) bool {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	wasOverloaded := m.queueOverloadedLocked(m.nativePolicy)
	m.nativePolicy = native
	m.requiresRunning = false
	states := make(map[queueMarks]bool)
	poll := false
	for _, policy := range append([]*config.OverloadConfig{native}, policies...) {
		if !policy.Enabled() {
			continue
		}
		poll = true
		m.requiresRunning = m.requiresRunning || policy.SoftMaxRequestsRunning > 0
		trip, clear := policy.Marks()
		if trip > 0 {
			marks := queueMarks{trip, clear}
			state := m.queueOverloads[marks]
			if m.latestCounts.hasWaiting && !m.latestCollected.IsZero() && time.Since(m.latestCollected) <= sampleStalenessLimit {
				state = marks.overloaded(m.latestCounts.waiting, state)
			}
			states[marks] = state
		}
	}
	m.queueOverloads = states
	if !poll {
		m.latestCounts = requestCounts{}
		m.latestCollected = time.Time{}
		BackendQueueDepth.DeleteLabelValues(m.model, m.host)
		BackendRunningRequests.DeleteLabelValues(m.model, m.host)
		BackendPendingPromptTokens.DeleteLabelValues(m.model, m.host)
		BackendPrefillSpeed.DeleteLabelValues(m.model, m.host)
	}
	m.publishOverloadLocked(wasOverloaded)
	return poll
}

func (m *enclaveMetrics) run(ctx context.Context, interval time.Duration) {
	defer m.wg.Done()

	// Initial scrape, then on each tick.
	m.scrape(ctx)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.scrape(ctx)
		}
	}
}

func (m *enclaveMetrics) scrape(ctx context.Context) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("https://%s/metrics", m.host), nil)
	if err != nil {
		log.WithFields(log.Fields{
			"model":   m.model,
			"enclave": m.host,
		}).Debugf("metrics request creation failed: %v", err)
		return
	}
	if key, _ := pollAPIKey.Load().(string); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	m.stateMu.Lock()
	m.dispatchedBeforePoll, m.polling = m.dispatchedSinceSample.Load(), true
	m.stateMu.Unlock()
	resp, err := m.client.Do(req)
	if err != nil {
		log.WithFields(log.Fields{
			"model":   m.model,
			"enclave": m.host,
		}).Debugf("metrics poll failed: %v", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		log.WithFields(log.Fields{
			"model":   m.model,
			"enclave": m.host,
			"status":  resp.StatusCode,
		}).Debug("metrics poll returned non-OK status")
		return
	}

	counts, err := extractRequestCounts(resp.Body)
	if err != nil {
		log.WithFields(log.Fields{
			"model":   m.model,
			"enclave": m.host,
		}).Debugf("metrics parse failed: %v", err)
		return
	}
	log.WithFields(log.Fields{
		"model":            m.model,
		"enclave":          m.host,
		"requests_waiting": counts.waiting,
		"requests_running": counts.running,
	}).Debug("polled vLLM metrics")

	if counts.hasWaiting {
		BackendQueueDepth.WithLabelValues(m.model, m.host).Set(counts.waiting)
	} else {
		BackendQueueDepth.DeleteLabelValues(m.model, m.host)
	}
	if counts.hasRunning {
		BackendRunningRequests.WithLabelValues(m.model, m.host).Set(counts.running)
	} else {
		BackendRunningRequests.DeleteLabelValues(m.model, m.host)
	}
	if !m.supportsSample(counts) {
		log.WithFields(log.Fields{
			"model":   m.model,
			"enclave": m.host,
		}).Debug("metrics sample missing an enabled overload metric")
		return
	}

	m.updateLatest(counts, time.Now())
	if pending, known := m.pendingPromptTokens(); known {
		BackendPendingPromptTokens.WithLabelValues(m.model, m.host).Set(float64(pending))
	} else {
		BackendPendingPromptTokens.DeleteLabelValues(m.model, m.host)
	}
	if speed := counts.prefillSpeed(); speed > 0 {
		BackendPrefillSpeed.WithLabelValues(m.model, m.host).Set(speed)
	} else {
		BackendPrefillSpeed.DeleteLabelValues(m.model, m.host)
	}
}

func (m *enclaveMetrics) shutdown() {
	m.mu.Lock()
	cancel := m.cancel
	m.cancel = nil
	m.mu.Unlock()

	if cancel != nil {
		cancel()
		m.wg.Wait()
		log.WithFields(log.Fields{
			"model":   m.model,
			"enclave": m.host,
		}).Info("stopped vLLM metrics polling")
	}
}

func extractRequestCounts(r io.Reader) (requestCounts, error) {
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(r)
	if err != nil {
		return requestCounts{}, err
	}
	var counts requestCounts
	for _, metric := range []struct {
		name    string
		value   *float64
		present *bool
	}{
		{waitingMetricName, &counts.waiting, &counts.hasWaiting},
		{runningMetricName, &counts.running, &counts.hasRunning},
	} {
		for _, sample := range families[metric.name].GetMetric() {
			var value float64
			switch {
			case sample.Gauge != nil:
				value = sample.Gauge.GetValue()
			case sample.Untyped != nil:
				value = sample.Untyped.GetValue()
			default:
				return requestCounts{}, fmt.Errorf("metric %s is not a gauge", metric.name)
			}
			if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
				return requestCounts{}, fmt.Errorf("invalid request count for %s", metric.name)
			}
			*metric.value += value
			*metric.present = true
		}
	}
	// No overload tier reads the pending tokens, so a bad series leaves the
	// figure unknown instead of failing the sample.
	for _, sample := range families[pendingMetricName].GetMetric() {
		value := sample.GetGauge().GetValue()
		if sample.Gauge == nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			counts.pending, counts.hasPending = 0, false
			break
		}
		counts.pending += value
		counts.hasPending = true
	}
	// No overload tier reads the prefill sums either.
	tokens, hasTokens := histogramSum(families[prefillTokensMetricName])
	seconds, hasSeconds := histogramSum(families[prefillSecondsMetricName])
	if hasTokens && hasSeconds {
		counts.prefillTokens, counts.prefillSeconds, counts.hasPrefill = tokens, seconds, true
	}
	return counts, nil
}

// histogramSum adds the sums of a histogram family's series. It reports
// false for a family that is missing, is not a histogram, or holds a sum
// that is not a valid total.
func histogramSum(family *dto.MetricFamily) (float64, bool) {
	samples := family.GetMetric()
	if len(samples) == 0 {
		return 0, false
	}
	var total float64
	for _, sample := range samples {
		value := sample.GetHistogram().GetSampleSum()
		if sample.Histogram == nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			return 0, false
		}
		total += value
	}
	return total, true
}

func (m *enclaveMetrics) supportsSample(counts requestCounts) bool {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	return counts.hasWaiting && (!m.requiresRunning || counts.hasRunning)
}

func (m *enclaveMetrics) updateLatest(counts requestCounts, ts time.Time) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	wasOverloaded := m.queueOverloadedLocked(m.nativePolicy)
	m.latestCounts = counts
	m.latestCollected = ts
	// The count restarts where the sample was asked for, or here for a
	// sample that no poll of this backend fetched.
	counted := m.dispatchedSinceSample.Load()
	if m.polling {
		counted, m.polling = m.dispatchedBeforePoll, false
	}
	m.dispatchedSinceSample.Add(-counted)
	m.polls++
	copy(m.charged[1:], m.charged[:chargePolls-1])
	m.charged[0] = 0
	if counts.hasWaiting {
		for marks, state := range m.queueOverloads {
			m.queueOverloads[marks] = marks.overloaded(counts.waiting, state)
		}
	}
	m.publishOverloadLocked(wasOverloaded)
}

func (m *enclaveMetrics) latestSample() (requestCounts, time.Time) {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	return m.latestCounts, m.latestCollected
}

// pendingPromptTokens returns the prompt tokens the backend had still to
// compute at its latest sample plus those charged since, and whether a fresh
// sample reported the figure.
func (m *enclaveMetrics) pendingPromptTokens() (int, bool) {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	pending := int64(m.latestCounts.pending)
	for _, tokens := range m.charged {
		pending += tokens
	}
	return int(pending), m.latestCounts.hasPending && time.Since(m.latestCollected) <= sampleStalenessLimit
}

// requestsInFlight returns the backend's requests in flight for the load cap
// as every router counts them: the running and waiting requests of its
// engines at the latest sample plus the growth of this router's own count
// since that sample was asked for, which it cannot hold, and never fewer
// than local, this router's own count. Requests of other routers show only
// in the engines' figure. It reports false, with local, when no fresh sample
// counts the running requests.
func (m *enclaveMetrics) requestsInFlight(local int64) (int64, bool) {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	counts := m.latestCounts
	if !counts.hasRunning || m.latestCollected.IsZero() || time.Since(m.latestCollected) > sampleStalenessLimit {
		return local, false
	}
	sampled := int64(counts.running + counts.waiting)
	return max(local, sampled+max(0, m.dispatchedSinceSample.Load())), true
}

// prefillSpeed returns the backend's prefill speed at its latest sample (see
// requestCounts.prefillSpeed). The figure covers the engines' whole life, so
// a sample that has gone stale still holds it.
func (m *enclaveMetrics) prefillSpeed() float64 {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	return m.latestCounts.prefillSpeed()
}

// chargePrompt counts a request's prompt tokens as pending work of the
// backend until release is called or chargePolls polls have completed since
// the charge, whichever comes first. The engine's figure does not hold a
// request it has not queued yet, and it holds the request from then on.
func (m *enclaveMetrics) chargePrompt(tokens int) (release func()) {
	m.stateMu.Lock()
	charged := m.polls
	m.charged[0] += int64(tokens)
	m.stateMu.Unlock()
	return sync.OnceFunc(func() {
		m.stateMu.Lock()
		defer m.stateMu.Unlock()
		if age := m.polls - charged; age < chargePolls {
			m.charged[age] -= int64(tokens)
		}
	})
}

func (m *enclaveMetrics) queueOverloadedLocked(policy *config.OverloadConfig) bool {
	if policy == nil || policy.MaxRequestsWaiting <= 0 {
		return false
	}
	trip, clear := policy.Marks()
	return m.queueOverloads[queueMarks{trip, clear}]
}

// sampleStalenessLimit bounds how long a load sample drives routing. It is a
// fixed window rather than a multiple of the poll interval: at a 1s cadence, deriving it from the
// interval would fail open after a single slow scrape (the scrape client
// timeout alone is 5s). 15s means roughly three consecutive timed-out
// scrapes must elapse before the safety net is dropped.
const sampleStalenessLimit = 15 * time.Second

func (m *enclaveMetrics) publishOverloadLocked(wasOverloaded bool) {
	overloaded := m.queueOverloadedLocked(m.nativePolicy)
	fields := log.Fields{
		"model":            m.model,
		"enclave":          m.host,
		"requests_waiting": m.latestCounts.waiting,
		"requests_running": m.latestCounts.running,
	}
	if m.nativePolicy != nil {
		trip, clear := m.nativePolicy.Marks()
		fields["max_requests_waiting"] = trip
		fields["clear_requests_waiting"] = clear
	}
	// The two message strings below predate hysteresis and are load-bearing:
	// external log-based alerts may key on them, so keep them stable and
	// evolve the structured fields instead.
	switch {
	case overloaded && !wasOverloaded:
		log.WithFields(fields).Warn("overload threshold exceeded")
		OverloadEventsTotal.WithLabelValues(m.model, m.host).Inc()
	case !overloaded && wasOverloaded:
		log.WithFields(fields).Info("queue depth back below overload threshold")
		RecoveryEventsTotal.WithLabelValues(m.model, m.host).Inc()
	}

	if overloaded {
		BackendOverloaded.WithLabelValues(m.model, m.host).Set(1)
	} else {
		BackendOverloaded.WithLabelValues(m.model, m.host).Set(0)
	}
}
