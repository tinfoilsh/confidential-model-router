package cacheroute

import (
	"container/list"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// DefaultMaxKeys bounds the shadow table (a few hundred bytes per entry).
// Size it so capacity evictions stay ≈ 0; see KeyEvictionsTotal.
const DefaultMaxKeys = 100_000

// retentionFactor keeps entries alive past the classification window so
// RepeatIntervalSeconds can see re-arrivals beyond it. Expiring at exactly
// the window would truncate the histogram at the very boundary the data is
// meant to tune.
const retentionFactor = 4

// setShrinkHold is how long a set's rate must ask for fewer replicas,
// without interruption, before the set of a model that keys by conversation
// shrinks, to the largest size asked for in that time. It grows at once. A
// rate near a split threshold would otherwise move conversations to the
// extra replica and back. A hold without any request is no sign that fewer
// replicas are wanted: the set keeps its size for another hold.
const setShrinkHold = 10 * time.Minute

// sweepInterval and sweepChunk bound the background eviction of expired
// entries. Stale warmth is also handled at touch time, so sweeping is a
// memory bound, not a correctness one.
const (
	sweepInterval = 30 * time.Second
	sweepChunk    = 1024
)

// talkRetention is how long the tracker keeps a conversation key that has no
// request in flight: the span its request rate looks back.
const talkRetention = 2 * time.Minute

// Reuse classifications for ReuseTotal and ReusePromptBytesTotal.
const (
	// ReuseFirstSeen: key not in the table, or nothing warm for it
	// anymore.
	ReuseFirstSeen = "first_seen"
	// ReuseRepeatWarm: the actual pick was already warm for this key.
	ReuseRepeatWarm = "repeat_warm"
	// ReuseRepeatCold: the key was warm somewhere other than the pick —
	// the reuse cache-aware routing would have captured.
	ReuseRepeatCold = "repeat_cold"
)

// Outcomes for SpeedHomesTotal.
const (
	// SpeedHomeSame: the speed weights rest the key where the unweighted
	// order does, or no replica's speed is known.
	SpeedHomeSame = "same"
	// SpeedHomeMoved: the speed weights rest the key on another replica.
	SpeedHomeMoved = "moved"
)

// Shadow is the cache-aware routing engine: a bounded, evicting table keyed
// by routing key records where each key's requests actually landed. On
// shadow pools Observe only measures; on enforced pools Decide drives
// replica selection and ObserveLanding records it. Per-key state never
// leaves this process.
type Shadow struct {
	mu      sync.Mutex
	entries map[string]*entry // table key: model \x00 routing key
	// One LRU list per retention duration; expiry is lastSeen plus a fixed
	// multiple of retention, so WITHIN a list LRU order is expiry order and
	// the sweeper can pop expired entries from the back. A single global
	// list would not have that property across models with different
	// retention windows, stranding expired entries behind an unexpired
	// long-retention one.
	lists map[time.Duration]*list.List
	// Live tracked-keys aggregate by (model, home, r), maintained on every
	// insert/touch/evict so Collect never has to walk the table under the
	// request path's mutex.
	counts  map[group]int
	maxKeys int
	// talks holds the conversation keys of requests in flight and of the
	// last talkRetention, by model and key (see hotLocked).
	talks map[string]*talk
	// talkOrder lists the keys of talks by last arrival, latest first, so
	// the sweeper drops idle ones from the back in bounded chunks.
	talkOrder *list.List

	now  func() time.Time
	done chan struct{}
}

// group identifies one tracked-keys gauge series.
type group struct {
	model, home string
	r           int
}

// entry is the per-key state.
type entry struct {
	model    string
	lastSeen time.Time
	expiry   time.Time

	// warm maps replica hostname → when this key last landed there.
	// Entries older than the retention window are pruned on touch.
	warm map[string]time.Time

	rateWindow

	// Last observed HRW home and replication factor, mirrored into
	// Shadow.counts.
	home string
	r    int

	// held is the size the key's set holds under conversation keys, before
	// the replicas available clip it, heldSeen when its hold started, and
	// asked the largest size the rate has asked for since, zero when no
	// request came (see setSize).
	held     int
	heldSeen time.Time
	asked    int

	// moved is the replica the load cap last sent this key to, and
	// movedSeen when the key was last routed there. Under StayAfterMove
	// it leads the key's ranking for the retention window after that: its
	// cache holds the key's latest requests, which the replicas the key
	// left do not.
	moved     string
	movedSeen time.Time

	retention time.Duration // which of Shadow.lists holds elem
	elem      *list.Element
}

// rateWindow is a two-bucket sliding-window request rate.
type rateWindow struct {
	windowStart time.Time
	prevCount   int
	curCount    int
}

// talk is what the tracker knows of one conversation key: its request rate
// and how many of its requests are in flight.
type talk struct {
	rateWindow
	inFlight int
	lastSeen time.Time
	elem     *list.Element // in Shadow.talkOrder
}

// Option configures a Shadow.
type Option func(*Shadow)

// WithNowFunc injects a custom clock (for testing).
func WithNowFunc(f func() time.Time) Option {
	return func(s *Shadow) { s.now = f }
}

// WithMaxKeys overrides the table capacity (for testing).
func WithMaxKeys(n int) Option {
	return func(s *Shadow) { s.maxKeys = n }
}

// NewShadow creates a shadow tracker, registers its tracked-keys gauge with
// reg (nil means the default registerer), and starts the background
// sweeper. Close stops the sweeper.
func NewShadow(reg prometheus.Registerer, opts ...Option) *Shadow {
	s := &Shadow{
		entries:   make(map[string]*entry),
		lists:     make(map[time.Duration]*list.List),
		counts:    make(map[group]int),
		talks:     make(map[string]*talk),
		talkOrder: list.New(),
		maxKeys:   DefaultMaxKeys,
		now:       time.Now,
		done:      make(chan struct{}),
	}
	for _, o := range opts {
		o(s)
	}
	if reg == nil {
		reg = prometheus.DefaultRegisterer
	}
	reg.MustRegister(s)
	go s.sweeper()
	return s
}

// Close stops the background sweeper.
func (s *Shadow) Close() {
	close(s.done)
}

// Decision is one keyed request's routing decision, made before dispatch by
// Decide and consumed by ObserveLanding once the landing is known — one
// ranking and one pool snapshot per request, so the recorded replication
// factor is the one that actually shaped routing.
type Decision struct {
	// Order is the host preference. First the pick: the least-loaded of
	// the key's top-R replicas within the load cap, or — when the whole
	// warm set is over the cap — the least-loaded candidate overall. Then
	// the rest of the ranking, within-cap hosts before over-cap ones, so
	// an unacceptable pick spills to the next-warmest host that the cap
	// still allows. For a model that keys by conversation, the pick and the
	// ranking are those of Request.pick.
	Order []string

	pool    Pool
	home    string
	r       int
	demoted bool // the load cap displaced the warm pick
	elapsed time.Duration
}

// Decide computes the routing decision for a keyed request on an enforced
// pool. Nil when the request is not keyed or the pool is too small — the
// caller falls back to random selection — and on a recovered panic, so a
// derivation bug degrades to random routing instead of failing the request.
// Read-only: rate and warmth accounting happen at landing time.
func (s *Shadow) Decide(model string, req *Request, pool Pool, cfg Settings) (d *Decision) {
	start := time.Now()
	defer func() {
		if r := recover(); r != nil {
			RequestsTotal.WithLabelValues(model, string(OutcomeError)).Inc()
			d = nil
		}
	}()

	if req == nil || req.Outcome != OutcomeKeyed || pool.Size < 2 || len(pool.Candidates) == 0 {
		return nil
	}
	req.weights = placingWeights(pool.Candidates, cfg)
	ranked := rankBy(req.Key, pool.Candidates, req.weights)
	home := ranked[0].Host
	r, moved := s.peek(model, req.Key, len(ranked), cfg)
	ranked = led(ranked, moved)
	// The demotion is metered at landing (see observe), not here: a request
	// this decision routes can still be rejected before dispatch, and a
	// demotion count without a landing would diverge from every other
	// cache-route series exactly during the overload windows it is read in.
	req.hot = s.hot(model, req, cfg)
	pick, demoted := req.pick(ranked, r, cfg.MaxInflightDelta)
	// Over-cap hosts sink below every within-cap one so overload spill from
	// the pick falls through to the key's next warm *eligible* copy instead
	// of re-concentrating on an already-deep replica.
	order := make([]string, 0, len(ranked))
	order = append(order, pick)
	if delta := cfg.MaxInflightDelta; delta >= 0 {
		limit := minInFlight(ranked) + delta
		for _, c := range ranked {
			if c.Host != pick && c.InFlight <= limit {
				order = append(order, c.Host)
			}
		}
		for _, c := range ranked {
			if c.Host != pick && c.InFlight > limit {
				order = append(order, c.Host)
			}
		}
	} else {
		for _, c := range ranked {
			if c.Host != pick {
				order = append(order, c.Host)
			}
		}
	}
	return &Decision{
		Order:   order,
		pool:    pool,
		home:    home,
		r:       r,
		demoted: demoted,
		elapsed: time.Since(start),
	}
}

// Observe runs the shadow pipeline for one request after the production
// selector has picked a replica: classify the request against the table,
// compute the would-be pick, update state, increment metrics. It must never
// affect the request — panics are recovered into OutcomeError.
func (s *Shadow) Observe(model string, req *Request, pool Pool, actualHost string, cfg Settings) {
	s.observe(model, req, pool, actualHost, nil, cfg)
}

// ObserveLanding records the landing of a dispatch routed by d, reusing the
// decision's pool snapshot and ranking so the metrics describe the decision
// that was actually made.
func (s *Shadow) ObserveLanding(model string, req *Request, d *Decision, actualHost string, cfg Settings) {
	s.observe(model, req, d.pool, actualHost, d, cfg)
}

func (s *Shadow) observe(model string, req *Request, pool Pool, actualHost string, d *Decision, cfg Settings) {
	start := time.Now()
	defer func() {
		if r := recover(); r != nil {
			RequestsTotal.WithLabelValues(model, string(OutcomeError)).Inc()
		}
		var elapsed time.Duration
		if req != nil {
			elapsed = req.elapsed
		}
		if d != nil {
			elapsed += d.elapsed
		}
		ComputeSeconds.Observe((elapsed + time.Since(start)).Seconds())
	}()

	if req.Outcome != OutcomeKeyed {
		RequestsTotal.WithLabelValues(model, string(req.Outcome)).Inc()
		return
	}
	if pool.Size < 2 {
		RequestsTotal.WithLabelValues(model, string(OutcomePoolTooSmall)).Inc()
		return
	}
	if len(pool.Candidates) == 0 {
		// Unreachable while the pool snapshot falls back to all
		// replicas, but never rank over nothing.
		RequestsTotal.WithLabelValues(model, string(OutcomePoolTooSmall)).Inc()
		return
	}

	res := s.observeKeyed(model, req, pool.Candidates, actualHost, d, cfg)

	RequestsTotal.WithLabelValues(model, string(OutcomeKeyed)).Inc()
	ReuseTotal.WithLabelValues(model, res.reuse).Inc()
	ReusePromptBytesTotal.WithLabelValues(model, res.reuse).Add(float64(req.PromptBytes))
	if res.repeat {
		RepeatIntervalSeconds.WithLabelValues(model).Observe(res.interval.Seconds())
	}
	KeyRPM.WithLabelValues(model).Observe(res.rpm)
	// Counted here for enforced decisions and shadow simulations alike, so
	// both modes meter demotions over the same population as every other
	// series: requests that landed.
	if res.demoted {
		LoadDemotionsTotal.WithLabelValues(model).Inc()
	}
	if req.boundMoved {
		PromptBoundMovesTotal.WithLabelValues(model).Inc()
	}
	if cfg.SpeedWeights != ModeOff {
		SpeedHomesTotal.WithLabelValues(model, speedHome(req, pool.Candidates, res.r)).Inc()
	}

	// A breaker probe serves from outside the ranked membership (health
	// beats cache), so the dispatch was not a random draw from the
	// candidates and the pick-vs-random comparison is meaningless for it.
	// Reuse and warmth above stay valid — the probe really warms that
	// replica — but counting these requests in the pick metrics would
	// deflate the match rate during exactly the degraded windows dashboards
	// get read. Match rate = random_match / picks stays unbiased, and
	// keyed − picks measures health-forced dispatch volume.
	if !hostIn(pool.Candidates, actualHost) {
		return
	}
	if req.hot {
		HotConversationPicksTotal.WithLabelValues(model).Inc()
	}
	if d != nil || cfg.Mode == ModeEnforced {
		// The landing is the cache-aware pick (modulo overload spill), so
		// record the real routed distribution — labeled with the
		// replication factor that shaped the routing when a decision is
		// available — and leave the random comparison quiet.
		PicksTotal.WithLabelValues(model, actualHost, strconv.Itoa(res.r)).Inc()
		return
	}
	PicksTotal.WithLabelValues(model, res.pick, strconv.Itoa(res.r)).Inc()
	if res.pick == actualHost {
		RandomMatchTotal.WithLabelValues(model).Inc()
	}
}

// peek reads the size of a key's set among n replicas at its current request
// rate (see entry.setSize) and the replica that leads its ranking after a
// move (see entry.movedTo), without recording an arrival.
func (s *Shadow) peek(model string, key Key, n int, cfg Settings) (r int, moved string) {
	tableKey := model + "\x00" + string(key[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.entries[tableKey]; e != nil {
		now := s.now()
		return e.setSize(e.peekRate(now), n, now, cfg), e.movedTo(now, cfg)
	}
	return replicationFactor(0, cfg.SplitThresholdRPM, n), ""
}

// hostIn reports whether host is one of the candidates.
func hostIn(candidates []Candidate, host string) bool {
	for _, c := range candidates {
		if c.Host == host {
			return true
		}
	}
	return false
}

// keyedResult is what observeKeyed computes under the lock, so the metric
// increments can happen outside it.
type keyedResult struct {
	reuse    string
	repeat   bool // the key was already in the table
	interval time.Duration
	rpm      float64
	pick     string // capped least-loaded of the top-R ranking; unset when a Decision was supplied
	demoted  bool   // the load cap displaced the warm pick; unset when a Decision was supplied
	r        int
}

// observeKeyed does the table touch, classification, and ranking for one
// keyed request under a single lock acquisition. When d is non-nil the
// dispatch was routed by that decision, so its home and replication factor
// are recorded instead of re-deriving them.
func (s *Shadow) observeKeyed(model string, req *Request, candidates []Candidate, actualHost string, d *Decision, cfg Settings) keyedResult {
	now := s.now()
	// Scope the table key by model: the routing key contains no model id,
	// so the same salted prompt sent to two models collides — but warmth
	// is per-model replicas.
	tableKey := model + "\x00" + string(req.Key[:])

	s.mu.Lock()
	defer s.mu.Unlock()

	var res keyedResult
	e, ok := s.entries[tableKey]
	if !ok {
		e = s.insertLocked(model, tableKey, cfg.Retention)
		res.reuse = ReuseFirstSeen
	} else {
		res.repeat = true
		res.interval = now.Sub(e.lastSeen)
		s.touchLocked(e, cfg.Retention)

		for host, seen := range e.warm {
			if now.Sub(seen) > cfg.Retention {
				delete(e.warm, host)
			}
		}
		switch {
		case len(e.warm) == 0:
			// Everything went stale: cache-wise a first sighting.
			res.reuse = ReuseFirstSeen
		case !e.warm[actualHost].IsZero():
			res.reuse = ReuseRepeatWarm
		default:
			res.reuse = ReuseRepeatCold
		}
	}

	res.rpm = e.bumpRate(now)
	e.warm[actualHost] = now
	e.lastSeen = now
	e.expiry = now.Add(retentionFactor * cfg.Retention)

	home := ""
	// routed is where routing sent the key: the landing of an enforced
	// decision, the simulated pick of a shadow pool.
	routed := actualHost
	if d != nil {
		home, res.r = d.home, d.r
		res.demoted = d.demoted
	} else {
		req.weights = placingWeights(candidates, cfg)
		ranked := rankBy(req.Key, candidates, req.weights)
		home = ranked[0].Host
		ranked = led(ranked, e.movedTo(now, cfg))
		res.r = e.setSize(res.rpm, len(ranked), now, cfg)
		// The cap applies to the shadow pick too, so the simulated
		// placement distribution (PicksTotal) shows what enforcement
		// would actually do under the same settings.
		req.hot = s.hotLocked(model, req, cfg)
		res.pick, res.demoted = req.pick(ranked, res.r, cfg.MaxInflightDelta)
		routed = res.pick
	}
	switch {
	case res.demoted:
		e.moved, e.movedSeen = routed, now
	case routed == e.moved:
		e.movedSeen = now
	}
	wanted := replicationFactor(res.rpm, cfg.SplitThresholdRPM, len(candidates))
	if expired := now.Sub(e.heldSeen) >= setShrinkHold; wanted >= e.held || expired {
		if expired && e.asked > 0 {
			e.held = e.asked
		}
		e.held, e.heldSeen, e.asked = max(e.held, wanted), now, 0
	}
	if wanted < e.held {
		e.asked = max(e.asked, wanted)
	}
	s.shiftCountLocked(model, e.home, e.r, home, res.r)
	e.home, e.r = home, res.r

	return res
}

// shiftCountLocked moves an entry between tracked-keys groups. An empty
// oldHome means the entry is new; an empty newHome means it is leaving.
// Caller holds s.mu.
func (s *Shadow) shiftCountLocked(model, oldHome string, oldR int, newHome string, newR int) {
	if oldHome == newHome && oldR == newR {
		return
	}
	if oldHome != "" {
		g := group{model, oldHome, oldR}
		if s.counts[g]--; s.counts[g] <= 0 {
			delete(s.counts, g)
		}
	}
	if newHome != "" {
		s.counts[group{model, newHome, newR}]++
	}
}

// listFor returns the LRU list for a retention duration, creating it on
// first use. Caller holds s.mu.
func (s *Shadow) listFor(retention time.Duration) *list.List {
	l := s.lists[retention]
	if l == nil {
		l = list.New()
		s.lists[retention] = l
	}
	return l
}

// touchLocked moves an entry to the front of its retention list, migrating
// it when the model's configured retention changed. Caller holds s.mu.
func (s *Shadow) touchLocked(e *entry, retention time.Duration) {
	if e.retention == retention {
		s.lists[e.retention].MoveToFront(e.elem)
		return
	}
	tableKey := e.elem.Value
	s.lists[e.retention].Remove(e.elem)
	e.retention = retention
	e.elem = s.listFor(retention).PushFront(tableKey)
}

// insertLocked adds a fresh entry, evicting the least-recently-touched one
// across all retention lists at capacity. Caller holds s.mu.
func (s *Shadow) insertLocked(model, tableKey string, retention time.Duration) *entry {
	if len(s.entries) >= s.maxKeys {
		var oldest *list.Element
		var oldestSeen time.Time
		for _, l := range s.lists {
			back := l.Back()
			if back == nil {
				continue
			}
			if seen := s.entries[back.Value.(string)].lastSeen; oldest == nil || seen.Before(oldestSeen) {
				oldest, oldestSeen = back, seen
			}
		}
		if oldest != nil {
			s.evictLocked(oldest, "capacity")
		}
	}
	e := &entry{
		model:     model,
		warm:      make(map[string]time.Time, 4),
		retention: retention,
	}
	e.elem = s.listFor(retention).PushFront(tableKey)
	s.entries[tableKey] = e
	return e
}

// evictLocked removes an entry given its list element. Caller holds s.mu.
func (s *Shadow) evictLocked(elem *list.Element, reason string) {
	tableKey := elem.Value.(string)
	e := s.entries[tableKey]
	KeyEvictionsTotal.WithLabelValues(e.model, reason).Inc()
	s.shiftCountLocked(e.model, e.home, e.r, "", 0)
	delete(s.entries, tableKey)
	s.lists[e.retention].Remove(elem)
}

// bumpRate records one request and returns the sliding-window rate in
// requests/minute: two fixed one-minute buckets, interpolated by position
// within the current minute so the rate doesn't sawtooth at boundaries.
func (e *rateWindow) bumpRate(now time.Time) float64 {
	minute := now.Truncate(time.Minute)
	switch {
	case e.windowStart.Equal(minute):
		e.curCount++
	case minute.Sub(e.windowStart) == time.Minute:
		e.prevCount = e.curCount
		e.curCount = 1
		e.windowStart = minute
	default: // first request, or a gap of more than a minute
		e.prevCount = 0
		e.curCount = 1
		e.windowStart = minute
	}
	frac := now.Sub(minute).Seconds() / 60
	return float64(e.prevCount)*(1-frac) + float64(e.curCount)
}

// peekRate is bumpRate without the arrival: the sliding-window rate as of
// now, aging the window forward when the minute has rolled over.
func (e *rateWindow) peekRate(now time.Time) float64 {
	minute := now.Truncate(time.Minute)
	frac := now.Sub(minute).Seconds() / 60
	switch {
	case e.windowStart.Equal(minute):
		return float64(e.prevCount)*(1-frac) + float64(e.curCount)
	case minute.Sub(e.windowStart) == time.Minute:
		return float64(e.curCount) * (1 - frac)
	default:
		return 0
	}
}

// setSize returns the size of the key's set among n replicas at the given
// request rate. Under conversation keys the set keeps the size it holds until
// the rate has asked for less for setShrinkHold, and then takes the largest
// size the rate asked for in that time. It keeps its size when no request
// came in that time.
func (e *entry) setSize(rpm float64, n int, now time.Time, cfg Settings) int {
	r := replicationFactor(rpm, cfg.SplitThresholdRPM, n)
	if cfg.KeyByConversation {
		held := e.held
		if now.Sub(e.heldSeen) >= setShrinkHold && e.asked > 0 {
			held = e.asked
		}
		r = max(r, min(held, n))
	}
	return r
}

// movedTo returns the replica the load cap moved the key to, where the
// model's keys stay after a move and while that replica is still assumed
// warm for the key, "" otherwise.
func (e *entry) movedTo(now time.Time, cfg Settings) string {
	if !cfg.StayAfterMove || now.Sub(e.movedSeen) > cfg.Retention {
		return ""
	}
	return e.moved
}

// Begin counts a request that landed as in flight for its conversation key
// and returns the function that ends it. It does nothing for a request
// without a conversation key.
func (s *Shadow) Begin(model string, req *Request) (end func()) {
	if req == nil || req.conversation == nil {
		return func() {}
	}
	tableKey := model + "\x00" + string(req.conversation[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.talks[tableKey]
	if t == nil {
		if len(s.talks) >= s.maxKeys {
			return func() {}
		}
		t = &talk{elem: s.talkOrder.PushFront(tableKey)}
		s.talks[tableKey] = t
	} else {
		s.talkOrder.MoveToFront(t.elem)
	}
	now := s.now()
	t.bumpRate(now)
	t.lastSeen = now
	t.inFlight++
	req.begun = true
	return sync.OnceFunc(func() {
		s.mu.Lock()
		t.inFlight--
		req.begun = false
		s.mu.Unlock()
	})
}

// hot reports whether the request's conversation key is busier than one
// conversation (see hotLocked).
func (s *Shadow) hot(model string, req *Request, cfg Settings) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hotLocked(model, req, cfg)
}

// hotLocked reports whether the request's conversation key is busier than
// one conversation: its requests arrive at the rate that widens a set
// (split_threshold_rpm) or faster while another of them is in flight. A
// conversation that is only fast sends one request after the other, and one
// that only overlaps is slow, so both keep their replica. The request itself
// is not another one when it is decided again after it began, as on a retry.
// Caller holds s.mu.
func (s *Shadow) hotLocked(model string, req *Request, cfg Settings) bool {
	if req.conversation == nil {
		return false
	}
	t := s.talks[model+"\x00"+string(req.conversation[:])]
	if t == nil {
		return false
	}
	others := t.inFlight
	if req.begun {
		others--
	}
	return others > 0 && t.peekRate(s.now()) >= cfg.SplitThresholdRPM
}

// sweeper drains expired entries until Close.
func (s *Shadow) sweeper() {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			s.sweep()
		}
	}
}

// sweep evicts expired entries from the cold end of each retention list in
// bounded chunks per lock acquisition. Within a list, touches move entries
// to the front and push expiry forward by the same fixed multiple, so LRU
// order is expiry order and the scan is O(expired), not O(table).
func (s *Shadow) sweep() {
	for {
		evicted := 0
		s.mu.Lock()
		now := s.now()
		for retention, l := range s.lists {
			for evicted < sweepChunk {
				back := l.Back()
				if back == nil {
					break
				}
				if s.entries[back.Value.(string)].expiry.After(now) {
					break
				}
				s.evictLocked(back, "ttl")
				evicted++
			}
			if l.Len() == 0 {
				delete(s.lists, retention)
			}
		}
		for evicted < sweepChunk {
			back := s.talkOrder.Back()
			if back == nil {
				break
			}
			key := back.Value.(string)
			t := s.talks[key]
			if now.Sub(t.lastSeen) <= talkRetention {
				break
			}
			if t.inFlight > 0 {
				// A request that outlives the retention keeps its key.
				t.lastSeen = now
				s.talkOrder.MoveToFront(back)
			} else {
				delete(s.talks, key)
				s.talkOrder.Remove(back)
			}
			evicted++
		}
		s.mu.Unlock()
		if evicted < sweepChunk {
			return
		}
	}
}

// Describe implements prometheus.Collector.
func (s *Shadow) Describe(ch chan<- *prometheus.Desc) {
	ch <- trackedKeysDesc
}

// Collect implements prometheus.Collector: it snapshots the incrementally
// maintained per-(model, home, r) counts — O(series), never a table walk, so
// a scrape cannot stall the request path behind the shared mutex. Only
// counts leave the lock; keys never do.
func (s *Shadow) Collect(ch chan<- prometheus.Metric) {
	type sample struct {
		g group
		n int
	}
	s.mu.Lock()
	samples := make([]sample, 0, len(s.counts))
	for g, n := range s.counts {
		samples = append(samples, sample{g, n})
	}
	s.mu.Unlock()

	for _, sm := range samples {
		ch <- prometheus.MustNewConstMetric(trackedKeysDesc, prometheus.GaugeValue, float64(sm.n), sm.g.model, sm.g.home, strconv.Itoa(sm.g.r))
	}
}

// placingWeights returns the pool's speed weights when the model places keys
// by them, and nil when it does not or no replica's speed is known.
func placingWeights(candidates []Candidate, cfg Settings) map[string]float64 {
	if cfg.SpeedWeights != ModeEnforced {
		return nil
	}
	return speedWeights(candidates)
}

// speedHome reports whether the pool's speed weights leave the request's key
// on the replica the unweighted order rests it on, for SpeedHomesTotal. r is
// the size of the key's set.
func speedHome(req *Request, candidates []Candidate, r int) string {
	weights := speedWeights(candidates)
	if weights == nil || req.restsOn(candidates, r, nil) == req.restsOn(candidates, r, weights) {
		return SpeedHomeSame
	}
	return SpeedHomeMoved
}
