package manager

import (
	"container/list"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/tinfoilsh/confidential-model-router/cacheroute"
)

// Placement by prompt work. On an enforced cache-route pool that sets
// place_by_prompt_work, a request is weighed on each replica of the tier and
// pool that selection chose for it, so that a large uncached prompt goes
// where the least prompt work waits and a light request does not wait behind
// one. Its score on a replica, lower being better, is the sum of
//
//   - pending, the prompt tokens that the replica has still to compute: what
//     its engine reported at the last sample of its metrics page, with what
//     the router forwarded to it since;
//   - own, the router's estimate of what the request has to compute there;
//   - for a heavy request, one that has at least heavyPromptTokens to compute
//     wherever it goes, heavyRunningTokens for each request that the replica
//     holds.
//
// The request keeps the replica that selection chose unless another, which
// the load cap accepts, scores lower by more than promptWorkMargin. A replica
// without a fresh report has no figure: while one of the replicas weighed is
// such a replica, the request keeps the replica that selection chose.

const (
	// heavyPromptTokens is how many prompt tokens a request has to compute
	// on every replica to be a heavy one.
	heavyPromptTokens = 100_000
	// heavyRunningTokens is what each request that a replica holds adds to
	// the score of a heavy request there.
	heavyRunningTokens = 50_000
	// promptWorkMargin is by how many tokens another replica has to score
	// lower for a request to leave the replica that selection chose: about
	// the prompt tokens that an engine computes in one step.
	promptWorkMargin = 8192
	// leastPromptWork is what a request is taken to compute at the least.
	leastPromptWork = 16
	// promptWorkMaxAge is how long ago the router may have asked for a
	// replica's report for requests to be weighed by it: the poll interval
	// with room for one slow poll. A large prompt is computed in seconds,
	// so an older figure says little.
	promptWorkMaxAge = 3 * time.Second
	// promptTurnsKept bounds the requests that the router remembers the
	// prompt and the replica of.
	promptTurnsKept = 1 << 16
)

// The labels of PromptWorkPlacementsTotal: the size of a request that is
// placed by prompt work and how it was decided. The last two outcomes are of
// requests that were not weighed, because a replica's metrics page had no
// fresh sample or lacked the engine's figure.
const (
	promptWorkLight = "light"
	promptWorkHeavy = "heavy"

	promptWorkKept       = "kept"
	promptWorkMoved      = "moved"
	promptWorkStale      = "stale"
	promptWorkUnreported = "unreported"
)

// promptLoad is what the router knows of the prompt tokens that a replica
// has still to compute.
type promptLoad struct {
	mu sync.Mutex
	// forwarded counts the tokens that the router took every request it
	// sent the replica to compute there.
	forwarded float64
	// reported is the engine's figure at the last sample of its metrics
	// page and holds the requests that it ran and queued then. sampledAt is
	// when the router asked for the page and sampledForwarded what
	// forwarded was then. reports is false when the page lacked the figure.
	reported, holds  float64
	sampledForwarded float64
	sampledAt        time.Time
	reports          bool
}

// charge counts tokens that the router forwards to the replica.
func (l *promptLoad) charge(tokens float64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.forwarded += tokens
}

// sent returns the tokens forwarded to the replica so far.
func (l *promptLoad) sent() float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.forwarded
}

// record takes a sample of the replica's metrics page, asked for at asked,
// when sent tokens had been forwarded. What the router forwards while the
// replica answers may be missing in the page: it counts as forwarded since,
// and the sample is as old as the question.
func (l *promptLoad) record(counts requestCounts, sent float64, asked time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reported, l.reports = counts.pending, counts.hasPending
	l.holds = counts.running + counts.waiting
	l.sampledForwarded, l.sampledAt = sent, asked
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
	return l.reported + l.forwarded - l.sampledForwarded, l.holds, ""
}

// promptTurn is a request that the router forwarded: the tokens of its
// prompt and the replica it went to.
type promptTurn struct {
	tokens float64
	host   string
}

// promptTurnKey names a prompt in promptTurns. The routing key scopes it to
// its caller, so that equal prompts of two callers stay apart.
type promptTurnKey struct {
	model string
	key   cacheroute.Key
	turn  uint64
}

type promptTurnEntry struct {
	key  promptTurnKey
	turn promptTurn
}

// promptTurns remembers the latest keyed requests that the router forwarded,
// each by its whole prompt, to tell what a request that continues one of
// them has cached and where. It holds limit requests, of this router alone,
// and is lost when the router stops. Nothing in it leaves the process.
type promptTurns struct {
	mu      sync.Mutex
	limit   int
	entries map[promptTurnKey]*list.Element
	// written orders the entries, the one written last in front.
	written *list.List
}

func newPromptTurns(limit int) *promptTurns {
	return &promptTurns{limit: limit, entries: map[promptTurnKey]*list.Element{}, written: list.New()}
}

// last returns the request that req continues: the one whose whole prompt
// is the longest start of req's prompt.
func (t *promptTurns) last(model string, req *cacheroute.Request) (promptTurnKey, promptTurn, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, turn := range slices.Backward(req.Turns) {
		key := promptTurnKey{model, req.Key, turn}
		if entry := t.entries[key]; entry != nil {
			return key, entry.Value.(*promptTurnEntry).turn, true
		}
	}
	return promptTurnKey{}, promptTurn{}, false
}

// put records a request under key, in place of the one that it continues.
func (t *promptTurns) put(key, continues promptTurnKey, turn promptTurn) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if entry := t.entries[continues]; entry != nil {
		t.written.Remove(entry)
		delete(t.entries, continues)
	}
	if entry := t.entries[key]; entry != nil {
		entry.Value.(*promptTurnEntry).turn = turn
		t.written.MoveToFront(entry)
		return
	}
	if len(t.entries) >= t.limit {
		oldest := t.written.Back()
		delete(t.entries, t.written.Remove(oldest).(*promptTurnEntry).key)
	}
	t.entries[key] = t.written.PushFront(&promptTurnEntry{key, turn})
}

// PromptWork places one request by prompt work. A nil PromptWork is of a
// request that is not placed by it, and its methods do nothing.
type PromptWork struct {
	turns *promptTurns
	model string
	req   *cacheroute.Request
	// tokens is the request's prompt.
	tokens float64
	// last is the request that this one continues, recorded under
	// continues: its host is "" when the router forwarded none.
	last      promptTurn
	continues promptTurnKey
	// home is set for a later turn of a conversation that the router has no
	// request of: another router or an earlier process forwarded its turns,
	// or they left the table. It is the replica that the request's key ranks
	// first, where those turns are taken to have gone.
	home string
	// heavy is set when the request has at least heavyPromptTokens to
	// compute on every replica that it may go to.
	heavy bool
	// enclave is the replica that selection charged with the request and
	// outcome how it was decided.
	enclave *Enclave
	outcome string
}

// PromptWork returns what places a request of model by prompt work, nil when
// the model's settings s do not ask for it. d is the request's cache-route
// decision, nil for a request without one.
func (em *EnclaveManager) PromptWork(model string, req *cacheroute.Request, d *cacheroute.Decision, s cacheroute.Settings) *PromptWork {
	if em.promptTurns == nil || req == nil || !s.PlacesByWork {
		return nil
	}
	w := &PromptWork{
		turns:   em.promptTurns,
		model:   model,
		req:     req,
		tokens:  max(float64(req.PromptTokens), leastPromptWork),
		outcome: promptWorkKept,
	}
	var continued bool
	if w.continues, w.last, continued = em.promptTurns.last(model, req); !continued && req.Answered && d != nil {
		w.home = d.Home()
	}
	return w
}

// own is the prompt tokens that the request is taken to have to compute on
// host: what its prompt grew by on the replica that the request it continues
// went to, the least on the replica where turns that the router missed are
// taken to have gone, and its whole prompt on any other.
func (w *PromptWork) own(host string) float64 {
	switch host {
	case w.last.host:
		return max(w.tokens-w.last.tokens, leastPromptWork)
	case w.home:
		return leastPromptWork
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

// place returns the replica of candidates that takes the request: chosen,
// the one that selection picked among them, unless another scores lower by
// more than promptWorkMargin. Then it is the one that scores lowest, and of
// several with that score the one that order names first, or any of them
// when order names none. A replica that holds more than loadCap requests of
// the router beyond the candidate with the fewest takes no request from
// chosen; a negative loadCap is no cap. While a candidate has no score the
// request is not weighed and chosen takes it.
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
		w.outcome = promptWorkMoved
	}
	return best
}

// charge counts the request's own tokens on e as prompt work of e, which
// selection chose for it.
func (w *PromptWork) charge(e *Enclave) {
	if w == nil {
		return
	}
	w.enclave = e
	if e.metrics != nil {
		e.metrics.prompts.charge(w.own(e.host))
	}
}

// Forwarded records that the request is sent to the replica that selection
// chose for it, and counts how it was decided.
func (w *PromptWork) Forwarded() {
	if w == nil || w.enclave == nil {
		return
	}
	w.remember(w.enclave.host)
	size := promptWorkLight
	if w.heavy {
		size = promptWorkHeavy
	}
	PromptWorkPlacementsTotal.WithLabelValues(w.model, size, w.outcome).Inc()
}

// Retried records that the request is sent again, to next: the replica it
// was first sent to did not serve it.
func (w *PromptWork) Retried(next *Enclave) {
	if w == nil {
		return
	}
	w.charge(next)
	w.remember(next.host)
}

// remember records the request as the latest of its conversation, on host.
func (w *PromptWork) remember(host string) {
	if len(w.req.Turns) == 0 {
		return
	}
	whole := promptTurnKey{w.model, w.req.Key, w.req.Turns[len(w.req.Turns)-1]}
	w.turns.put(whole, w.continues, promptTurn{tokens: w.tokens, host: host})
}
