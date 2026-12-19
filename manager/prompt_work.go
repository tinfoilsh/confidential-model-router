package manager

import (
	"container/list"
	"context"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/tinfoilsh/confidential-model-router/cacheroute"
	"github.com/tinfoilsh/confidential-model-router/tokencount"
)

// Placement by prompt work. On an enforced cache-route pool that sets
// place_by_prompt_work, a request is weighed on each replica of the tier and
// pool that selection chose for it: a large uncached prompt is best where
// the least prompt work waits, and a light request where it does not wait
// behind one. Its score on a replica, lower being better, is the sum of
//
//   - pending, the prompt tokens that the replica has still to compute: what
//     its engine reported at the last sample of its metrics page, with the
//     requests that the router forwarded to it and still counts;
//   - own, the router's estimate of what the request has to compute there;
//   - for a heavy request, one that has at least heavyPromptTokens to compute
//     wherever it goes, heavyRunningTokens for each request that the replica
//     holds.
//
// Prompt work places the request on the replica that selection chose unless
// another, which the load cap accepts, scores lower by more than
// promptWorkMargin. A replica without a fresh report has no figure: while one
// of the replicas weighed is such a replica, the request is not weighed.
//
// A model that enforces the placement sends the request to the replica that
// prompt work places it on. One that observes it sends every request to the
// replica that selection chose, and counts one that prompt work places on
// another as a request that would move.

const (
	// heavyPromptTokens is how many prompt tokens a request has to compute
	// on every replica to be a heavy one.
	heavyPromptTokens = 100_000
	// heavyRunningTokens is what each request that a replica holds adds to
	// the score of a heavy request there.
	heavyRunningTokens = 50_000
	// promptWorkMargin is by how many tokens another replica has to score
	// lower for prompt work to place a request there and not on the replica
	// that selection chose: about the prompt tokens that an engine computes
	// in one step.
	promptWorkMargin = 8192
	// leastPromptWork is what a request is taken to compute at the least,
	// and mostPromptTokens the most that its prompt is taken to hold: no
	// model serves a longer context.
	leastPromptWork  = 16
	mostPromptTokens = 1 << 20
	// promptWorkMaxAge is how long ago the router may have asked for a
	// replica's report for requests to be weighed by it: the poll interval
	// with room for one slow poll. A large prompt is computed in seconds,
	// so an older figure says little.
	promptWorkMaxAge = 3 * time.Second
	// promptChargeHold is for how long after it forwards a request the
	// router counts the request beside the engine's figure. It is an
	// estimate of the time that a replica takes to receive, parse and
	// tokenize a large prompt before its engine queues it and reports it.
	promptChargeHold = 2 * time.Second
	// sharedPrefixWeight is the weight of the latest response in the shared
	// prefix that the router keeps for a routing key.
	sharedPrefixWeight = 0.2
	// promptsKept bounds the prompts that the router remembers the replica
	// of, and the routing keys that it keeps a shared prefix for.
	promptsKept = 1 << 16
)

// The labels of PromptWorkPlacementsTotal: the size of a request that is
// placed by prompt work and how it was decided. A request that moved was
// sent to the replica that prompt work placed it on, and not to the one that
// selection chose. A request that would move is one that prompt work places
// on another replica than the one it is sent to.
// The last two outcomes are of requests that were not weighed, because a
// replica's metrics page had no fresh sample or lacked the engine's figure.
const (
	promptWorkLight = "light"
	promptWorkHeavy = "heavy"

	promptWorkKept       = "kept"
	promptWorkMoved      = "moved"
	promptWorkWouldMove  = "would_move"
	promptWorkStale      = "stale"
	promptWorkUnreported = "unreported"
)

// promptCharge is a request that the router forwarded to a replica: the
// tokens that it took the request to compute there and when it forwarded it.
type promptCharge struct {
	tokens float64
	at     time.Time
}

// promptLoad is what the router knows of the prompt tokens that a replica
// has still to compute.
type promptLoad struct {
	mu sync.Mutex
	// charged holds the requests that the router forwarded to the replica
	// and counts beside the engine's figure: each until the replica has
	// computed its prompt or the request ends, and no longer than until a
	// sample that the router asked for promptChargeHold after it forwarded
	// the request, which is taken to hold it. Until then a request may be
	// counted twice, and is never missed.
	charged map[*PromptWork]promptCharge
	// forwarded is the tokens of the requests in charged.
	forwarded float64
	// reported is the engine's figure at the last sample of its metrics
	// page and holds the requests that it ran and queued then. sampledAt is
	// when the router asked for the page. reports is false when the page
	// lacked the figure.
	reported, holds float64
	sampledAt       time.Time
	reports         bool
}

// charge counts the tokens of w, which the router forwards to the replica.
func (l *promptLoad) charge(w *PromptWork, tokens float64, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.charged == nil {
		l.charged = map[*PromptWork]promptCharge{}
	}
	l.forwarded += tokens - l.charged[w].tokens
	l.charged[w] = promptCharge{tokens: tokens, at: now}
}

// release stops counting w beside the engine's figure.
func (l *promptLoad) release(w *PromptWork) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.forwarded -= l.charged[w].tokens
	delete(l.charged, w)
}

// record takes a sample of the replica's metrics page that the router asked
// for at asked. The sample is as old as the question.
func (l *promptLoad) record(counts requestCounts, asked time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reported, l.reports = counts.pending, counts.hasPending
	l.holds = counts.running + counts.waiting
	l.sampledAt = asked
	for w, charge := range l.charged {
		if asked.Sub(charge.at) >= promptChargeHold {
			l.forwarded -= charge.tokens
			delete(l.charged, w)
		}
	}
}

// counted is the tokens of the requests that the router counts beside the
// engine's figure.
func (l *promptLoad) counted() float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.forwarded
}

// pending returns the prompt tokens that the replica has still to compute
// and the requests that it holds. unusable is why it has no figure, "" when
// it has one.
func (l *promptLoad) pending(now time.Time) (tokens, holds float64, unusable string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case l.sampledAt.IsZero() || now.Sub(l.sampledAt) > promptWorkMaxAge:
		return 0, 0, promptWorkStale
	case !l.reports:
		return 0, 0, promptWorkUnreported
	}
	return l.reported + l.forwarded, l.holds, ""
}

// recent keeps a value for each of the limit keys that were written last.
type recent[K comparable, V any] struct {
	limit   int
	entries map[K]*list.Element
	// written orders the entries, the one written last in front.
	written *list.List
}

type recentEntry[K comparable, V any] struct {
	key   K
	value V
}

func newRecent[K comparable, V any](limit int) *recent[K, V] {
	return &recent[K, V]{limit: limit, entries: map[K]*list.Element{}, written: list.New()}
}

func (r *recent[K, V]) get(key K) (value V, ok bool) {
	if entry := r.entries[key]; entry != nil {
		return entry.Value.(*recentEntry[K, V]).value, true
	}
	return value, false
}

func (r *recent[K, V]) put(key K, value V) {
	if entry := r.entries[key]; entry != nil {
		entry.Value.(*recentEntry[K, V]).value = value
		r.written.MoveToFront(entry)
		return
	}
	if len(r.entries) >= r.limit {
		oldest := r.written.Back()
		delete(r.entries, r.written.Remove(oldest).(*recentEntry[K, V]).key)
	}
	r.entries[key] = r.written.PushFront(&recentEntry[K, V]{key, value})
}

func (r *recent[K, V]) forget(key K) {
	if entry := r.entries[key]; entry != nil {
		r.written.Remove(entry)
		delete(r.entries, key)
	}
}

// promptTurn is a request that the router forwarded: the tokens of its
// prompt and the replica it went to.
type promptTurn struct {
	tokens float64
	host   string
}

// promptKey names the prompts of one routing key of a model, which scopes
// them to their caller: equal prompts of two callers stay apart.
type promptKey struct {
	model string
	key   cacheroute.Key
}

// promptTurnKey names one prompt, by its hash.
type promptTurnKey struct {
	promptKey
	turn uint64
}

// promptMemory is what the router remembers to estimate what a request has
// cached and where. turns holds the latest keyed requests that it forwarded,
// each by its whole prompt, to tell the request that another continues.
// prefixes holds, for a routing key, the key's shared prefix: a moving mean
// of the prompt tokens that the replicas the key is spread over had cached
// for the requests that opened a conversation. Each holds limit entries, of
// this router's requests alone, and is lost when the router stops. Nothing
// in them leaves the process.
type promptMemory struct {
	mu       sync.Mutex
	turns    *recent[promptTurnKey, promptTurn]
	prefixes *recent[promptKey, float64]
}

func newPromptMemory(limit int) *promptMemory {
	return &promptMemory{turns: newRecent[promptTurnKey, promptTurn](limit), prefixes: newRecent[promptKey, float64](limit)}
}

// recall returns the request that req continues, the one whose whole prompt
// is the longest start of req's prompt, and the shared prefix of req's
// routing key, 0 before the first response that tells it.
func (m *promptMemory) recall(model string, req *cacheroute.Request) (continues promptTurnKey, last promptTurn, continued bool, prefix float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prefix, _ = m.prefixes.get(promptKey{model, req.Key})
	for _, turn := range slices.Backward(req.Turns) {
		key := promptTurnKey{promptKey{model, req.Key}, turn}
		if last, continued = m.turns.get(key); continued {
			return key, last, true, prefix
		}
	}
	return promptTurnKey{}, promptTurn{}, false, prefix
}

// forwarded records a request under key, in place of the one that it
// continues.
func (m *promptMemory) forwarded(key, continues promptTurnKey, turn promptTurn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.turns.forget(continues)
	m.turns.put(key, turn)
}

// learned takes the cached tokens of one response into the shared prefix
// of key.
func (m *promptMemory) learned(key promptKey, cached float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if mean, known := m.prefixes.get(key); known {
		cached = (1-sharedPrefixWeight)*mean + sharedPrefixWeight*cached
	}
	m.prefixes.put(key, cached)
}

// PromptWork places one request by prompt work. A nil PromptWork is of a
// request that is not placed by it, and its methods do nothing.
type PromptWork struct {
	memory *promptMemory
	model  string
	req    *cacheroute.Request
	// tokens is the request's prompt.
	tokens float64
	// last is the request that this one continues, recorded under
	// continues, when continued is set.
	last      promptTurn
	continues promptTurnKey
	continued bool
	// spread is the replicas that the request's key is spread over, the
	// one it ranks first in front, none for a request without a cache-route
	// decision. prefix is the key's shared prefix: the prompt tokens that
	// such a replica is taken to have cached for any request of the key.
	spread []string
	prefix float64
	// heavy is set when the request has at least heavyPromptTokens to
	// compute on every replica that it may go to.
	heavy bool
	// moves is set when the request is sent to the replica that prompt work
	// places it on.
	moves bool
	// enclave is the replica that the request is sent to and outcome how
	// that was decided, "" for a request that prompt work did not place.
	// charged is set while the request counts as prompt work of enclave,
	// and learns when its usage tells the shared prefix of its key.
	enclave *Enclave
	outcome string
	charged bool
	learns  bool
}

// PromptWork returns what places a request of model by prompt work, nil when
// the model's settings s do not ask for it. d is the request's cache-route
// decision, nil for a request without one.
func (em *EnclaveManager) PromptWork(model string, req *cacheroute.Request, d *cacheroute.Decision, s cacheroute.Settings) *PromptWork {
	if em.prompts == nil || req == nil || !s.PlacesByWork {
		return nil
	}
	w := &PromptWork{
		memory: em.prompts,
		model:  model,
		req:    req,
		tokens: min(max(float64(req.PromptTokens), leastPromptWork), mostPromptTokens),
		moves:  s.MovesByWork,
	}
	if req.Outcome != cacheroute.OutcomeKeyed {
		return w
	}
	w.continues, w.last, w.continued, w.prefix = em.prompts.recall(model, req)
	if d != nil {
		w.spread = d.Spread()
	}
	return w
}

// own is the prompt tokens that the request is taken to have to compute on
// host:
//
//   - on the replica that served the request it continues, what its prompt
//     grew by;
//   - for a later turn that continues no request the router remembers, on
//     the replica that its key ranks first, what follows the model's last
//     answer in its prompt: its earlier turns are taken to be cached there,
//     where the cache route sends them while load allows;
//   - on any other replica that its key is spread over, its prompt without
//     the key's shared prefix;
//   - its whole prompt on every other replica.
func (w *PromptWork) own(host string) float64 {
	switch {
	case w.continued && host == w.last.host:
		return max(w.tokens-w.last.tokens, leastPromptWork)
	case !w.continued && w.req.Later && len(w.spread) > 0 && host == w.spread[0]:
		return min(max(float64(w.req.NewTokens), leastPromptWork), w.tokens)
	case slices.Contains(w.spread, host):
		return max(math.Floor(w.tokens-w.prefix), leastPromptWork)
	}
	return w.tokens
}

// weigh sets heavy from the replicas that the request may go to, by tier
// and pool.
func (w *PromptWork) weigh(buckets [tierCount][2][]*Enclave) {
	least := w.tokens
	for _, byPool := range buckets {
		for _, candidates := range byPool {
			for _, enclave := range candidates {
				least = min(least, w.own(enclave.host))
			}
		}
	}
	w.heavy = least >= heavyPromptTokens
}

// score is what the request costs on e, lower being better. unusable is why
// e has no score, "" when it has one.
func (w *PromptWork) score(e *Enclave, now time.Time) (score float64, unusable string) {
	if e.metrics == nil {
		return 0, promptWorkStale
	}
	pending, holds, unusable := e.metrics.prompts.pending(now)
	if unusable != "" {
		return 0, unusable
	}
	score = pending + w.own(e.host)
	if w.heavy {
		// The router's own requests bound what a sample tells from below:
		// those it sent since the sample are not in it.
		score += heavyRunningTokens * max(holds, float64(e.inflight.Load()))
	}
	return score, ""
}

// place returns the replica of candidates that prompt work places the
// request on: chosen, the one that selection picked among them, unless
// another scores lower by more than promptWorkMargin. Then it is the one
// that scores lowest, and of several with that score the one that order
// names first, or any of them when order names none. A replica that holds
// more than loadCap requests of the router beyond the candidate with the
// fewest takes no request from chosen; a negative loadCap is no cap. While a
// candidate has no score the request is not weighed and is placed on chosen.
func (w *PromptWork) place(chosen *Enclave, candidates []*Enclave, order []string, loadCap int, now time.Time) *Enclave {
	w.outcome = promptWorkKept
	scores := make([]float64, len(candidates))
	var limit float64
	fewest := chosen.inflight.Load()
	for i, enclave := range candidates {
		score, unusable := w.score(enclave, now)
		if unusable != "" {
			w.outcome = unusable
			return chosen
		}
		scores[i] = score
		if enclave == chosen {
			limit = score - promptWorkMargin
		}
		fewest = min(fewest, enclave.inflight.Load())
	}
	best, lowest, first, ties := chosen, limit, 0, 0
	for i, enclave := range candidates {
		if enclave == chosen || scores[i] >= limit {
			continue
		}
		if loadCap >= 0 && enclave.inflight.Load()-fewest > int64(loadCap) {
			continue
		}
		rank := slices.Index(order, enclave.host)
		if rank < 0 {
			rank = len(order)
		}
		switch {
		case best == chosen || scores[i] < lowest || scores[i] == lowest && rank < first:
			best, lowest, first, ties = enclave, scores[i], rank, 1
		case scores[i] == lowest && rank == first:
			if ties++; rand.IntN(ties) == 0 {
				best = enclave
			}
		}
	}
	if best != chosen {
		w.outcome = promptWorkWouldMove
		if w.moves {
			w.outcome = promptWorkMoved
		}
	}
	return best
}

// charge counts the request's own tokens on e as prompt work of e, which the
// request is sent to, and no longer on the replica it was sent to before.
func (w *PromptWork) charge(e *Enclave) {
	if w == nil {
		return
	}
	w.release()
	w.enclave = e
	w.learns = !w.continued && !w.req.Later && slices.Contains(w.spread, e.host)
	if e.metrics != nil {
		e.metrics.prompts.charge(w, w.own(e.host), time.Now())
		w.charged = true
	}
}

// release stops counting the request as prompt work of its replica.
func (w *PromptWork) release() {
	if w.charged {
		w.enclave.metrics.prompts.release(w)
		w.charged = false
	}
}

// Forwarded records that the request is sent to its replica: the one that
// prompt work placed it on for a model that enforces the placement, the one
// that selection chose for any other. It counts how that was decided. A
// request that prompt work did not place is not counted: one that is a
// replica's recovery probe, or that goes to a replica as the last resort.
func (w *PromptWork) Forwarded() {
	if w == nil || w.enclave == nil {
		return
	}
	w.remember(w.enclave.host)
	if w.outcome == "" {
		return
	}
	size := promptWorkLight
	if w.heavy {
		size = promptWorkHeavy
	}
	PromptWorkPlacementsTotal.WithLabelValues(w.model, size, w.outcome).Inc()
}

// Retried records that the request is sent again, to next: the replica it
// was first sent to did not serve it and has none of its work.
func (w *PromptWork) Retried(next *Enclave) {
	if w == nil {
		return
	}
	w.charge(next)
	w.remember(next.host)
}

// Computed records that the replica has computed the request's prompt: its
// engine no longer reports it, and the router no longer counts it.
func (w *PromptWork) Computed() {
	if w == nil {
		return
	}
	w.release()
}

// Done records that the request ended, whatever its end: served, refused,
// failed or canceled, it is no prompt work of its replica.
func (w *PromptWork) Done() {
	if w == nil {
		return
	}
	w.release()
}

// remember records the request as the latest of its conversation, on host.
func (w *PromptWork) remember(host string) {
	if len(w.req.Turns) == 0 {
		return
	}
	whole := promptTurnKey{promptKey{w.model, w.req.Key}, w.req.Turns[len(w.req.Turns)-1]}
	w.memory.forwarded(whole, w.continues, promptTurn{tokens: w.tokens, host: host})
}

// learn takes the usage of the request's response into the shared prefix of
// its routing key, when the request opened a conversation on a replica that
// the key is spread over: what such a replica had cached of a prompt that
// shares only the key. The cached tokens are taken in the measure of the
// router's own estimate of the prompt, which own subtracts them from.
func (w *PromptWork) learn(usage *tokencount.Usage) {
	if w == nil || !w.learns || usage.PromptTokens <= 0 {
		return
	}
	cached, known := usage.CachedPromptTokens()
	if !known {
		return
	}
	w.memory.learned(promptKey{w.model, w.req.Key}, w.tokens*float64(cached)/float64(usage.PromptTokens))
}

type promptWorkKey struct{}

// WithPromptWork attaches w to ctx for the proxy's usage handler, which
// alone sees a response's usage. Retried replays share it.
func WithPromptWork(ctx context.Context, w *PromptWork) context.Context {
	if w == nil {
		return ctx
	}
	return context.WithValue(ctx, promptWorkKey{}, w)
}

func promptWorkFrom(ctx context.Context) *PromptWork {
	w, _ := ctx.Value(promptWorkKey{}).(*PromptWork)
	return w
}
