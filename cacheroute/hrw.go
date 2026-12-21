package cacheroute

import (
	"math"
	"slices"
	"strings"

	"github.com/cespare/xxhash/v2"
)

// Candidate is a replica the selector could pick: its stable enclave
// hostname (the HRW identity, which must survive redeploys or keys re-home
// on every release) and its live in-flight request count. PendingTokens is
// the prompt tokens it had still to compute at its last load sample, and
// PendingKnown whether a fresh sample reported them. Speed is the prompt
// tokens a second its engines have computed while prefilling since they
// started, zero when unknown.
type Candidate struct {
	Host          string
	InFlight      int
	PendingTokens int
	PendingKnown  bool
	Speed         float64
}

// Pool is a model's replica set at selection time. Size is the configured
// replica count. Candidates are the breaker-closed replicas, falling back
// to all replicas when every breaker is open.
type Pool struct {
	Size       int
	Candidates []Candidate
}

// rank orders candidates by rendezvous (HRW) score for key, highest first:
// score = xxhash64(key ‖ host). The key is fixed-width and already
// uniformly distributed, so no framing or cryptographic hash is needed.
// Ties break to the lexicographically smaller host so every router agrees.
// The caller's slice is not modified.
func rank(key Key, candidates []Candidate) []Candidate {
	ranked := slices.Clone(candidates)
	scores := make(map[string]uint64, len(ranked))
	var d xxhash.Digest
	for _, c := range ranked {
		d.Reset()
		d.Write(key[:])
		d.WriteString(c.Host)
		scores[c.Host] = d.Sum64()
	}
	slices.SortFunc(ranked, func(a, b Candidate) int {
		switch sa, sb := scores[a.Host], scores[b.Host]; {
		case sa > sb:
			return -1
		case sa < sb:
			return 1
		default:
			return strings.Compare(a.Host, b.Host)
		}
	})
	return ranked
}

// led moves host to the head of ranked in place and keeps the order of the
// rest. A host that is not ranked, "" included, leaves the ranking as it is.
func led(ranked []Candidate, host string) []Candidate {
	i := slices.IndexFunc(ranked, func(c Candidate) bool { return c.Host == host })
	if i <= 0 {
		return ranked
	}
	lead := ranked[i]
	copy(ranked[1:i+1], ranked[:i])
	ranked[0] = lead
	return ranked
}

// replicationFactor is the size of a key's warm set: roughly one replica
// per replica's-worth of traffic, at least 1, at most the pool.
func replicationFactor(rpm, thresholdRPM float64, poolSize int) int {
	if thresholdRPM <= 0 || poolSize <= 1 {
		return 1
	}
	r := int(math.Ceil(rpm / thresholdRPM))
	if r < 1 {
		r = 1
	}
	if r > poolSize {
		r = poolSize
	}
	return r
}

// leastLoaded picks the candidate with the fewest in-flight requests; ties
// go to the earlier (higher-ranked) entry, favoring the key's home.
func leastLoaded(ranked []Candidate) Candidate {
	best := ranked[0]
	for _, c := range ranked[1:] {
		if c.InFlight < best.InFlight {
			best = c
		}
	}
	return best
}

// minInFlight returns the smallest in-flight count among candidates.
func minInFlight(candidates []Candidate) int {
	m := candidates[0].InFlight
	for _, c := range candidates[1:] {
		if c.InFlight < m {
			m = c.InFlight
		}
	}
	return m
}

// cappedPick is leastLoaded over the key's warm set (ranked[:r]) subject to
// the load cap: a warm candidate is eligible only while it is at most delta
// requests deeper than the least-loaded candidate in the whole ranking.
// Comparing against the pool minimum rather than an absolute level means a
// uniformly busy pool keeps its warm picks — the cap only bites when
// stickiness has made a replica an outlier. When the entire warm set is over
// the cap the pick falls back to the least-loaded candidate overall (within
// the cap by definition) and demoted reports the sacrificed warm pick.
// A negative delta disables the cap.
func cappedPick(ranked []Candidate, r, delta int) (host string, demoted bool) {
	if delta < 0 {
		return leastLoaded(ranked[:r]).Host, false
	}
	limit := minInFlight(ranked) + delta
	best := -1
	for i, c := range ranked[:r] {
		if c.InFlight <= limit && (best < 0 || c.InFlight < ranked[best].InFlight) {
			best = i
		}
	}
	if best >= 0 {
		return ranked[best].Host, false
	}
	return leastLoaded(ranked).Host, true
}

// pick chooses the request's replica among ranked, whose first r candidates
// are its key's set. Without a conversation key, or with a hot one (see
// Shadow.hotLocked), it is cappedPick. With one,
// it puts the set in the conversation key's rendezvous order, in place, and
// takes the first candidate of ranked within the load cap (see withinCap): a
// replica of the set, else the next replica of the set key's order, which
// demoted reports. When every candidate within the in-flight limit is over
// the request's bound of pending prompt tokens, the one of them with the
// least pending serves.
func (req *Request) pick(ranked []Candidate, r, delta int) (host string, demoted bool) {
	if req.conversation == nil || req.hot {
		return cappedPick(ranked, r, delta)
	}
	copy(ranked, rank(*req.conversation, ranked[:r]))
	limit := math.MaxInt
	if delta >= 0 {
		limit = minInFlight(ranked) + delta
	}
	i := slices.IndexFunc(ranked, func(c Candidate) bool { return req.withinCap(c, limit) })
	if i < 0 {
		for j, c := range ranked {
			if c.InFlight <= limit && (i < 0 || c.PendingTokens < ranked[i].PendingTokens) {
				i = j
			}
		}
	}
	req.boundMoved = i != slices.IndexFunc(ranked, func(c Candidate) bool { return c.InFlight <= limit })
	return ranked[i].Host, i >= r
}

// withinCap reports whether the load cap allows the candidate for the
// request: its in-flight count is within limit and, when the request has a
// bound and the replica a fresh figure of pending prompt tokens, that figure
// is within the bound as well.
func (req *Request) withinCap(c Candidate, limit int) bool {
	if req.pendingBound > 0 && c.PendingKnown && c.PendingTokens > req.pendingBound {
		return false
	}
	return c.InFlight <= limit
}
