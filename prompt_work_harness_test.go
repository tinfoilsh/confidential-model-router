//go:build localharness

package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/tinfoilsh/confidential-model-router/manager"
)

// workReplica is a model replica whose metrics page tells the prompt tokens
// that it has still to compute, unless it is silent about them. While it is
// failing it answers no request.
type workReplica struct {
	pending atomic.Int64
	silent  atomic.Bool
	failing atomic.Bool
}

func (rep *workReplica) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/metrics" {
		io.Copy(io.Discard, r.Body)
		if rep.failing.Load() {
			http.Error(w, "engine unavailable", http.StatusBadGateway)
			return
		}
		io.WriteString(w, `{}`)
		return
	}
	io.WriteString(w, "vllm:num_requests_running 0\nvllm:num_requests_waiting 0\n")
	if !rep.silent.Load() {
		fmt.Fprintf(w, "vllm:remaining_uncached_prefill_tokens{state=\"running\"} %d\nvllm:remaining_uncached_prefill_tokens{state=\"queued\"} 0\n", rep.pending.Load())
	}
}

// workHarness is the router's handler in front of three replicas of one
// model whose cache route is routeSettings. Every request it sends has the
// same system prompt, long enough to be all of the routing key, so that the
// cache route names the same replica for all of them.
type workHarness struct {
	t        *testing.T
	em       *manager.EnclaveManager
	handler  *admissionHarness
	replicas map[string]*workReplica
	sent     int
}

func newWorkHarness(t *testing.T, routeSettings string) *workHarness {
	t.Helper()
	previous := *cacheSaltEnabled
	*cacheSaltEnabled = true
	t.Cleanup(func() { *cacheSaltEnabled = previous })
	cfg := fmt.Sprintf("models:\n  %s:\n    repo: org/test\n    enclaves: [replica-a, replica-b, replica-c]\n    cache_route: {mode: enforced, min_prompt_bytes: 1, split_threshold_rpm: 1000%s}\n", admissionTestModel, routeSettings)
	first := &workReplica{}
	em, handler := newAdmissionHarnessWithConfig(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"rate_limit":{"decision":"allowed","retry_after_seconds":0}}`)
	}), first, "", false, []byte(cfg))
	h := &workHarness{t: t, em: em, handler: handler, replicas: map[string]*workReplica{}}
	model, _ := em.GetModel(admissionTestModel)
	for host := range model.Enclaves {
		h.replicas[host] = first
	}
	for range 2 {
		replica := &workReplica{}
		h.replicas[addAdmissionBackend(t, em, admissionTestModel, replica)] = replica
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

// send sends a request that opens a conversation with a prompt of about
// tokens tokens, and returns the replica that served it.
func (h *workHarness) send(tokens int) string {
	h.t.Helper()
	h.sent++
	const bytesPerToken = 4
	user := fmt.Sprintf("request %d %s", h.sent, strings.Repeat("u", tokens*bytesPerToken))
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"system","content":%q},{"role":"user","content":%q}]}`, admissionTestModel, strings.Repeat("s", 2000), user)
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, admissionRequest("/v1/chat/completions", body, "tk_test"))
	h.handler.client.refreshes.Wait()
	if rec.Code != http.StatusOK {
		h.t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}
	return rec.Header().Get("Tinfoil-Enclave")
}

func workPlacements(size, outcome string) float64 {
	return testutil.ToFloat64(manager.PromptWorkPlacementsTotal.WithLabelValues(admissionTestModel, size, outcome))
}

// allWorkPlacements is every request counted as placed by prompt work.
func allWorkPlacements() float64 {
	var total float64
	for _, size := range []string{"heavy", "light"} {
		for _, outcome := range []string{"kept", "moved", "stale", "unreported"} {
			total += workPlacements(size, outcome)
		}
	}
	return total
}

func TestALargePromptIsKeptApartFromLightRequestsAndFromAnotherLargeOne(t *testing.T) {
	const light, large = 100, 120_000
	h := newWorkHarness(t, ", place_by_prompt_work: true")
	heavyKept, heavyMoved := workPlacements("heavy", "kept"), workPlacements("heavy", "moved")
	lightKept, lightMoved, lightUnreported := workPlacements("light", "kept"), workPlacements("light", "moved"), workPlacements("light", "unreported")

	// With every replica idle, requests go where the cache route sends them.
	h.poll()
	home := h.send(light)
	h.poll()
	if got := h.send(light); got != home {
		t.Fatalf("two requests with one routing key went to %s and %s on an idle pool", home, got)
	}

	// The replica is given a large prompt to compute. Before its engine
	// reports it, the router counts it there: a light request leaves.
	h.poll()
	if got := h.send(large); got != home {
		t.Fatalf("a large prompt on an idle pool went to %s, not to the cache route's %s", got, home)
	}
	if got := h.send(light); got == home {
		t.Error("a light request joined the replica that was just given a large prompt")
	}

	// The engine reports what it has left. A light request leaves only when
	// another replica is better by more than the margin of 8,192 tokens.
	h.replicas[home].pending.Store(8_000)
	h.poll()
	if got := h.send(light); got != home {
		t.Errorf("a light request left for %s although its replica has 8,000 tokens to compute", got)
	}
	h.replicas[home].pending.Store(9_000)
	h.poll()
	if got := h.send(light); got == home {
		t.Error("a light request stayed on a replica with 9,000 tokens to compute beside idle ones")
	}

	// A second large prompt does not join the first while another replica
	// has none, and a third takes the replica that is left.
	h.replicas[home].pending.Store(110_000)
	h.poll()
	if got := testutil.ToFloat64(manager.BackendPendingPromptTokens.WithLabelValues(admissionTestModel, home)); got != 110_000 {
		t.Errorf("the router exports %v tokens pending on %s, want 110000", got, home)
	}
	second := h.send(large)
	if second == home {
		t.Fatal("a second large prompt joined the first")
	}
	h.replicas[second].pending.Store(100_000)
	h.poll()
	if third := h.send(large); third == home || third == second {
		t.Errorf("a third large prompt went to %s, which computes one, and not to the idle replica", third)
	}

	// One replica's engine stops reporting: requests go where the cache
	// route sends them, whatever the other replicas report.
	for host, replica := range h.replicas {
		replica.silent.Store(host != home && host != second)
	}
	h.poll()
	if got := h.send(light); got != home {
		t.Errorf("with a replica that reports no figure a light request went to %s, not to the cache route's %s", got, home)
	}

	for name, got := range map[string]float64{
		"heavy kept":       workPlacements("heavy", "kept") - heavyKept,
		"heavy moved":      workPlacements("heavy", "moved") - heavyMoved,
		"light kept":       workPlacements("light", "kept") - lightKept,
		"light moved":      workPlacements("light", "moved") - lightMoved,
		"light unreported": workPlacements("light", "unreported") - lightUnreported,
	} {
		want := map[string]float64{"heavy kept": 1, "heavy moved": 2, "light kept": 3, "light moved": 2, "light unreported": 1}[name]
		if got != want {
			t.Errorf("%s: counted %v requests, want %v", name, got, want)
		}
	}
}

func TestARetriedLargePromptCountsOnTheReplicaThatServesIt(t *testing.T) {
	const light, large = 100, 120_000
	h := newWorkHarness(t, ", place_by_prompt_work: true")
	h.poll()
	home := h.send(light)
	h.poll()
	h.replicas[home].failing.Store(true)
	served := h.send(large)
	if served == home {
		t.Fatal("the failing replica served the request")
	}
	h.replicas[home].failing.Store(false)
	// The large prompt counts on the replica that the router first sent it
	// to and on the one that served it: a light request takes the third.
	if got := h.send(light); got == home || got == served {
		t.Errorf("a light request went to %s; the large prompt was sent to %s and served by %s", got, home, served)
	}
}

func TestWithoutTheSettingAReplicasPromptWorkMovesNoRequest(t *testing.T) {
	const light, large = 100, 120_000
	h := newWorkHarness(t, "")
	before := allWorkPlacements()
	h.poll()
	home := h.send(light)
	h.replicas[home].pending.Store(110_000)
	h.poll()
	for _, tokens := range []int{large, light, large, light} {
		if got := h.send(tokens); got != home {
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
