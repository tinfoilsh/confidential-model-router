//go:build localharness

package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/tinfoilsh/confidential-model-router/manager"
)

const (
	workLightTokens = 100
	workLargeTokens = 120_000
	// workHeldBytes is the size of a request body from which a holding
	// replica keeps the request.
	workHeldBytes = 100_000
)

// workReplica is a model replica whose metrics page tells the prompt tokens
// that it has still to compute, unless it is silent about them.
type workReplica struct {
	host    string
	pending atomic.Int64
	silent  atomic.Bool
	// answer is what the replica does with a request: nil serves it.
	answer atomic.Pointer[func(w http.ResponseWriter, r *http.Request)]
	// usage is the usage member of its responses, "" for none.
	usage atomic.Value
}

func (rep *workReplica) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/metrics" {
		io.WriteString(w, "vllm:num_requests_running 0\nvllm:num_requests_waiting 0\n")
		if !rep.silent.Load() {
			fmt.Fprintf(w, "vllm:remaining_uncached_prefill_tokens{state=\"running\"} %d\nvllm:remaining_uncached_prefill_tokens{state=\"queued\"} 0\n", rep.pending.Load())
		}
		return
	}
	if answer := rep.answer.Load(); answer != nil {
		(*answer)(w, r)
		return
	}
	io.Copy(io.Discard, r.Body)
	w.Header().Set("Content-Type", "application/json")
	if usage, _ := rep.usage.Load().(string); usage != "" {
		fmt.Fprintf(w, `{"choices":[{"message":{"content":"ok"}}],"usage":%s}`, usage)
		return
	}
	io.WriteString(w, `{}`)
}

// workHarness is the router's handler in front of replicas of one model
// whose cache route is routeSettings. Every request it sends has the same
// system prompt, long enough to be all of the routing key, so that the cache
// route names the same replica for all of them.
type workHarness struct {
	t        *testing.T
	em       *manager.EnclaveManager
	handler  *admissionHarness
	replicas map[string]*workReplica
	sent     atomic.Int64
}

func newWorkHarness(t *testing.T, routeSettings string, replicas int, overloaded bool) *workHarness {
	t.Helper()
	previous := *cacheSaltEnabled
	*cacheSaltEnabled = true
	t.Cleanup(func() { *cacheSaltEnabled = previous })
	cfg := fmt.Sprintf("models:\n  %s:\n    repo: org/test\n    enclaves: [replica-a, replica-b, replica-c]\n    cache_route: {mode: enforced, min_prompt_bytes: 1, split_threshold_rpm: 1000%s}\n", admissionTestModel, routeSettings)
	first := &workReplica{}
	em, handler := newAdmissionHarnessWithConfig(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"rate_limit":{"decision":"allowed","retry_after_seconds":0}}`)
	}), first, "", overloaded, []byte(cfg))
	h := &workHarness{t: t, em: em, handler: handler, replicas: map[string]*workReplica{}}
	model, _ := em.GetModel(admissionTestModel)
	for host := range model.Enclaves {
		first.host = host
		h.replicas[host] = first
	}
	for range replicas - 1 {
		replica := &workReplica{}
		replica.host = addAdmissionBackend(t, em, admissionTestModel, replica)
		h.replicas[replica.host] = replica
	}
	return h
}

// poll samples every replica's metrics page.
func (h *workHarness) poll() {
	h.t.Helper()
	if err := manager.PollPromptWorkForTest(h.t.Context(), h.em, admissionTestModel); err != nil {
		h.t.Fatal(err)
	}
}

// request is a request that opens a conversation with a prompt of about
// tokens tokens.
func (h *workHarness) request(ctx context.Context, tokens int, stream bool) *http.Request {
	const bytesPerToken = 4
	user := fmt.Sprintf("request %d %s", h.sent.Add(1), strings.Repeat("u", tokens*bytesPerToken))
	body := fmt.Sprintf(`{"model":%q,"stream":%t,"messages":[{"role":"system","content":%q},{"role":"user","content":%q}]}`, admissionTestModel, stream, strings.Repeat("s", 2000), user)
	return admissionRequest("/v1/chat/completions", body, "tk_test").WithContext(ctx)
}

// serve passes r to the router's handler as a server does, which ends a
// request that the handler aborts.
func (h *workHarness) serve(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if recovered := recover(); recovered != nil && recovered != http.ErrAbortHandler {
			panic(recovered)
		}
	}()
	h.handler.ServeHTTP(w, r)
}

// send sends a request of about tokens tokens and returns its response.
func (h *workHarness) send(ctx context.Context, tokens int) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.serve(rec, h.request(ctx, tokens, false))
	h.handler.client.refreshes.Wait()
	return rec
}

// served sends a request of about tokens tokens and returns the replica
// that served it.
func (h *workHarness) served(tokens int) string {
	h.t.Helper()
	rec := h.send(h.t.Context(), tokens)
	if rec.Code != http.StatusOK {
		h.t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}
	return rec.Header().Get("Tinfoil-Enclave")
}

// forwarded is the prompt tokens that the router counts on each replica for
// the requests it forwarded.
func (h *workHarness) forwarded() map[string]float64 {
	return manager.ForwardedPromptWorkForTest(h.em, admissionTestModel)
}

func (h *workHarness) nothingForwarded(when string) {
	h.t.Helper()
	for host, tokens := range h.forwarded() {
		if tokens != 0 {
			h.t.Errorf("%s: %v tokens still count on %s", when, tokens, host)
		}
	}
}

func workPlacements(size, outcome string) float64 {
	return testutil.ToFloat64(manager.PromptWorkPlacementsTotal.WithLabelValues(admissionTestModel, size, outcome))
}

// allWorkPlacements is every request counted as placed by prompt work.
func allWorkPlacements() float64 {
	var total float64
	for _, size := range []string{"heavy", "light"} {
		for _, outcome := range []string{"kept", "moved", "would_move", "stale", "unreported"} {
			total += workPlacements(size, outcome)
		}
	}
	return total
}

func TestALargePromptIsKeptApartFromLightRequestsAndFromAnotherLargeOne(t *testing.T) {
	h := newWorkHarness(t, ", place_by_prompt_work: enforce", 3, false)
	heavyKept, heavyMoved := workPlacements("heavy", "kept"), workPlacements("heavy", "moved")
	lightKept, lightMoved, lightUnreported := workPlacements("light", "kept"), workPlacements("light", "moved"), workPlacements("light", "unreported")

	// With every replica idle, requests go where the cache route sends them.
	h.poll()
	home := h.served(workLightTokens)

	// A light request leaves a replica whose engine reports prompt work
	// only when another is better by more than the margin of 8,192 tokens.
	h.replicas[home].pending.Store(8_000)
	h.poll()
	if got := h.served(workLightTokens); got != home {
		t.Errorf("a light request left for %s although its replica has 8,000 tokens to compute", got)
	}
	h.replicas[home].pending.Store(9_000)
	h.poll()
	if got := h.served(workLightTokens); got == home {
		t.Error("a light request stayed on a replica with 9,000 tokens to compute beside idle ones")
	}
	h.replicas[home].pending.Store(0)
	h.poll()

	// Every replica keeps the large prompts it is given until the test
	// lets them go, and tells where each arrived.
	arrived, release := make(chan string, len(h.replicas)), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(release) })
	defer letGo()
	hold := func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if len(body) > workHeldBytes {
			arrived <- r.Host
			<-release
		}
		io.WriteString(w, `{}`)
	}
	for _, replica := range h.replicas {
		replica.answer.Store(&hold)
	}
	var inFlight sync.WaitGroup
	large := func() string {
		inFlight.Go(func() { h.send(context.Background(), workLargeTokens) })
		return <-arrived
	}

	// The replica is given a large prompt to compute. Its engine has not
	// queued it when the router asks for its page, which reports nothing:
	// the router counts the prompt there, and a light request leaves.
	if got := large(); got != home {
		t.Fatalf("a large prompt on an idle pool went to %s, not to the cache route's %s", got, home)
	}
	h.poll()
	if got := h.forwarded()[home]; got < workLargeTokens {
		t.Fatalf("%v tokens count on %s after a poll that its engine answered with none, want the large prompt", got, home)
	}
	if got := h.served(workLightTokens); got == home {
		t.Error("a light request joined the replica that was just given a large prompt")
	}

	// A second large prompt does not join the first while another replica
	// has none, and a third takes the replica that is left.
	second := large()
	if second == home {
		t.Error("a second large prompt joined the first")
	}
	if third := large(); third == home || third == second {
		t.Errorf("a third large prompt went to %s, which computes one, and not to the idle replica", third)
	}
	letGo()
	inFlight.Wait()
	h.nothingForwarded("after every request ended")

	// One replica's engine stops reporting: requests go where the cache
	// route sends them, whatever the other replicas report.
	h.replicas[home].pending.Store(110_000)
	for host, replica := range h.replicas {
		replica.silent.Store(host != home && host != second)
	}
	h.poll()
	if got := testutil.ToFloat64(manager.BackendPendingPromptTokens.WithLabelValues(admissionTestModel, home)); got != 110_000 {
		t.Errorf("the router exports %v tokens pending on %s, want 110000", got, home)
	}
	if got := h.served(workLightTokens); got != home {
		t.Errorf("with a replica that reports no figure a light request went to %s, not to the cache route's %s", got, home)
	}

	for name, got := range map[string]float64{
		"heavy kept":       workPlacements("heavy", "kept") - heavyKept,
		"heavy moved":      workPlacements("heavy", "moved") - heavyMoved,
		"light kept":       workPlacements("light", "kept") - lightKept,
		"light moved":      workPlacements("light", "moved") - lightMoved,
		"light unreported": workPlacements("light", "unreported") - lightUnreported,
	} {
		want := map[string]float64{"heavy kept": 1, "heavy moved": 2, "light kept": 2, "light moved": 2, "light unreported": 1}[name]
		if got != want {
			t.Errorf("%s: counted %v requests, want %v", name, got, want)
		}
	}
}

func TestARequestThatIsNotServedLeavesNoPromptWork(t *testing.T) {
	t.Run("refused for overload", func(t *testing.T) {
		h := newWorkHarness(t, ", place_by_prompt_work: observe", 1, true)
		if rec := h.send(t.Context(), workLargeTokens); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
		}
		h.nothingForwarded("after a refusal")
	})

	// counted is what the router counts on a replica while the replica
	// holds the request.
	watched := func(h *workHarness, counted *atomic.Int64, answer func(w http.ResponseWriter, r *http.Request)) {
		for _, replica := range h.replicas {
			held := func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				counted.Store(int64(h.forwarded()[replica.host]))
				answer(w, r)
			}
			replica.answer.Store(&held)
		}
	}

	t.Run("refused by the engine", func(t *testing.T) {
		h := newWorkHarness(t, ", place_by_prompt_work: observe", 2, false)
		var counted atomic.Int64
		watched(h, &counted, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"error":{"message":"the prompt is too long"}}`, http.StatusBadRequest)
		})
		if rec := h.send(t.Context(), workLargeTokens); rec.Code != http.StatusBadRequest {
			t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
		}
		if counted.Load() < workLargeTokens {
			t.Fatalf("%d tokens counted while the engine held the request", counted.Load())
		}
		h.nothingForwarded("after an engine error")
	})

	t.Run("canceled", func(t *testing.T) {
		h := newWorkHarness(t, ", place_by_prompt_work: observe", 2, false)
		ctx, cancel := context.WithCancel(t.Context())
		var counted atomic.Int64
		watched(h, &counted, func(w http.ResponseWriter, r *http.Request) {
			cancel()
			<-r.Context().Done()
		})
		h.send(ctx, workLargeTokens)
		if counted.Load() < workLargeTokens {
			t.Fatalf("%d tokens counted while the engine held the request", counted.Load())
		}
		h.nothingForwarded("after a cancel")
	})

	t.Run("sent again to another replica", func(t *testing.T) {
		h := newWorkHarness(t, ", place_by_prompt_work: observe", 3, false)
		h.poll()
		home := h.served(workLightTokens)
		failing := func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "engine unavailable", http.StatusBadGateway)
		}
		h.replicas[home].answer.Store(&failing)
		var onFailed, onServing atomic.Int64
		for host, replica := range h.replicas {
			if host == home {
				continue
			}
			serving := func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				counts := h.forwarded()
				onFailed.Store(int64(counts[home]))
				onServing.Store(int64(counts[replica.host]))
				io.WriteString(w, `{}`)
			}
			replica.answer.Store(&serving)
		}
		rec := h.send(t.Context(), workLargeTokens)
		if rec.Code != http.StatusOK || rec.Header().Get("Tinfoil-Enclave") == home {
			t.Fatalf("HTTP %d from %s", rec.Code, rec.Header().Get("Tinfoil-Enclave"))
		}
		if onFailed.Load() != 0 || onServing.Load() < workLargeTokens {
			t.Errorf("during the retry %d tokens count on the replica that failed and %d on the one that serves", onFailed.Load(), onServing.Load())
		}
		h.nothingForwarded("after the retried request")
	})
}

func TestAStreamedRequestIsNoPromptWorkOnceItsFirstTokenCame(t *testing.T) {
	h := newWorkHarness(t, ", place_by_prompt_work: observe", 2, false)
	var beforeToken atomic.Int64
	second, finish := make(chan struct{}), make(chan struct{})
	for _, replica := range h.replicas {
		streaming := func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n")
			w.(http.Flusher).Flush()
			beforeToken.Store(int64(h.forwarded()[replica.host]))
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n")
			w.(http.Flusher).Flush()
			<-second
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"second\"}}]}\n\n")
			w.(http.Flusher).Flush()
			<-finish
		}
		replica.answer.Store(&streaming)
	}
	reader, writer := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.serve(&streamRecorder{ResponseRecorder: httptest.NewRecorder(), body: writer}, h.request(t.Context(), workLargeTokens, true))
		writer.Close()
	}()
	// readTo reads the stream until it holds text.
	var seen strings.Builder
	readTo := func(text string) {
		t.Helper()
		chunk := make([]byte, 256)
		for !strings.Contains(seen.String(), text) {
			n, err := reader.Read(chunk)
			if err != nil {
				t.Fatalf("the stream ended before %q: %v after %q", text, err, seen.String())
			}
			seen.Write(chunk[:n])
		}
	}
	// The router has passed the first token on when it writes the second.
	readTo("first")
	close(second)
	readTo("second")
	var afterToken float64
	for _, tokens := range h.forwarded() {
		afterToken += tokens
	}
	close(finish)
	io.Copy(io.Discard, reader)
	<-done
	if beforeToken.Load() < workLargeTokens {
		t.Errorf("%d tokens counted before the first token, want the large prompt", beforeToken.Load())
	}
	if afterToken != 0 {
		t.Errorf("%v tokens still counted after the first token", afterToken)
	}
}

// streamRecorder hands every write to body as it comes.
type streamRecorder struct {
	*httptest.ResponseRecorder
	body io.Writer
}

func (r *streamRecorder) Write(b []byte) (int, error) { return r.body.Write(b) }

func TestAFirstTurnStaysWhereItsKeysPromptIsCached(t *testing.T) {
	const firstTurn = 5_000
	for _, cached := range []int{4_500, 0} {
		t.Run(fmt.Sprintf("%d of 5000 tokens cached", cached), func(t *testing.T) {
			h := newWorkHarness(t, ", place_by_prompt_work: enforce", 2, false)
			for _, replica := range h.replicas {
				replica.usage.Store(fmt.Sprintf(`{"prompt_tokens":5000,"completion_tokens":1,"total_tokens":5001,"prompt_tokens_details":{"cached_tokens":%d}}`, cached))
			}
			// The first conversation of the key tells how much of such a
			// prompt its replica has cached.
			h.poll()
			home := h.served(firstTurn)
			// With 9,000 tokens pending there, the next conversation stays
			// only for a prompt that is mostly cached.
			h.replicas[home].pending.Store(9_000)
			h.poll()
			if got := h.served(firstTurn); (got == home) != (cached > 0) {
				t.Errorf("with %d of 5000 prompt tokens cached on %s a first turn went to %s", cached, home, got)
			}
		})
	}
}

func TestWithoutTheSettingAReplicasPromptWorkMovesNoRequest(t *testing.T) {
	h := newWorkHarness(t, "", 3, false)
	before := allWorkPlacements()
	h.poll()
	home := h.served(workLightTokens)
	h.replicas[home].pending.Store(110_000)
	h.poll()
	for _, tokens := range []int{workLargeTokens, workLightTokens, workLargeTokens, workLightTokens} {
		if got := h.served(tokens); got != home {
			t.Errorf("a request of %d tokens went to %s, not to the cache route's %s", tokens, got, home)
		}
	}
	if got := allWorkPlacements() - before; got != 0 {
		t.Errorf("%v requests were counted as placed by prompt work", got)
	}
	if manager.BackendPromptWorkReported.DeleteLabelValues(admissionTestModel, home) {
		t.Error("prompt work is exported for a model without the setting")
	}
}

func TestObservedPromptWorkMovesNoRequest(t *testing.T) {
	h := newWorkHarness(t, ", place_by_prompt_work: observe", 3, false)
	h.poll()
	home := h.served(workLightTokens)
	// Every replica tells what the router counts on it and on the others
	// while it holds a request.
	var onServing, elsewhere atomic.Int64
	for _, replica := range h.replicas {
		counting := func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			for host, tokens := range h.forwarded() {
				if host == replica.host {
					onServing.Store(int64(tokens))
				} else {
					elsewhere.Add(int64(tokens))
				}
			}
			io.WriteString(w, `{}`)
		}
		replica.answer.Store(&counting)
	}

	// With 110,000 tokens pending on the replica that the cache route sends
	// them to, prompt work places every request on an idle replica. Each is
	// sent where it goes without the setting, and counts there.
	h.replicas[home].pending.Store(110_000)
	before, heavy, light := allWorkPlacements(), workPlacements("heavy", "would_move"), workPlacements("light", "would_move")
	for _, tokens := range []int{workLargeTokens, workLightTokens, workLargeTokens, workLightTokens} {
		h.poll()
		if got := h.served(tokens); got != home {
			t.Errorf("a request of %d tokens went to %s, not to the cache route's %s", tokens, got, home)
		}
		if onServing.Load() < int64(tokens) || elsewhere.Load() != 0 {
			t.Errorf("a request of %d tokens: %d tokens counted on the replica that served it and %d on the others", tokens, onServing.Load(), elsewhere.Load())
		}
	}
	h.nothingForwarded("after every request ended")
	if heavy, light = workPlacements("heavy", "would_move")-heavy, workPlacements("light", "would_move")-light; heavy != 2 || light != 2 {
		t.Errorf("%v heavy and %v light requests were counted as ones that would move, want 2 and 2", heavy, light)
	}
	if got := allWorkPlacements() - before; got != 4 {
		t.Errorf("%v requests were counted, want 4", got)
	}
}

func TestAnObservedFirstTurnCountsAsKeptWhereItsKeysPromptIsCached(t *testing.T) {
	const firstTurn = 5_000
	for _, tc := range []struct {
		cached  int
		outcome string
	}{
		{4_500, "kept"},
		{0, "would_move"},
	} {
		t.Run(fmt.Sprintf("%d of 5000 tokens cached", tc.cached), func(t *testing.T) {
			h := newWorkHarness(t, ", place_by_prompt_work: observe", 2, false)
			for _, replica := range h.replicas {
				replica.usage.Store(fmt.Sprintf(`{"prompt_tokens":5000,"completion_tokens":1,"total_tokens":5001,"prompt_tokens_details":{"cached_tokens":%d}}`, tc.cached))
			}
			// The first conversation of the key tells how much of such a
			// prompt its replica has cached.
			h.poll()
			home := h.served(firstTurn)
			// With 9,000 tokens pending there, prompt work keeps the next
			// conversation only for a prompt that is mostly cached. It is
			// sent to its key's replica either way.
			h.replicas[home].pending.Store(9_000)
			h.poll()
			before := workPlacements("light", tc.outcome)
			if got := h.served(firstTurn); got != home {
				t.Errorf("a first turn went to %s, not to the cache route's %s", got, home)
			}
			if got := workPlacements("light", tc.outcome) - before; got != 1 {
				t.Errorf("with %d of 5000 prompt tokens cached on %s a first turn was counted %v times as %s", tc.cached, home, got, tc.outcome)
			}
		})
	}
}
