//go:build localharness

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/tinfoilsh/confidential-model-router/cacheroute"
	"github.com/tinfoilsh/confidential-model-router/config"
	"github.com/tinfoilsh/confidential-model-router/manager"
)

const admissionTestOrg = "org_admission_test"
const admissionTestUser = "user_admission_test"

type admissionBackendRequest struct {
	path          string
	body          []byte
	header        http.Header
	contentLength int64
}

type admissionHarness struct {
	http.Handler
	client *routeContextClient
}

func (h *admissionHarness) warm(apiKey, model string) {
	h.client.refresh(context.Background(), apiKey, model, routeContextKey(apiKey, model))
	h.client.refreshes.Wait()
}

func newAdmissionHarness(t *testing.T, cp, backend http.Handler, org string, overloaded bool) (*manager.EnclaveManager, *admissionHarness) {
	t.Helper()
	models := []string{admissionTestModel, "nomic-embed-text", "qwen3-tts", "qwen3-tts-base", "voxtral-small-24b", "voxtral-mini-4b-realtime", "nemotron-3-diarization", "doc-upload", "websearch"}
	var cfg strings.Builder
	cfg.WriteString("models:\n")
	for _, name := range models {
		fmt.Fprintf(&cfg, "  %s: {repo: org/test}\n", name)
	}
	return newAdmissionHarnessWithConfig(t, cp, backend, org, overloaded, []byte(cfg.String()))
}

func newAdmissionHarnessWithConfig(t *testing.T, cp, backend http.Handler, org string, overloaded bool, cfg []byte) (*manager.EnclaveManager, *admissionHarness) {
	t.Helper()
	control := httptest.NewServer(cp)
	t.Cleanup(control.Close)
	upstream := httptest.NewUnstartedServer(backend)
	upstream.TLS = &tls.Config{Certificates: []tls.Certificate{ecdsaCert(t)}}
	upstream.StartTLS()
	t.Cleanup(upstream.Close)
	em, err := manager.NewAdmissionManagerForTest(cfg, control.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(em.Shutdown)
	for name := range em.Models() {
		if err := manager.InstallFakeEnclaveForTest(em, name, upstream); err != nil {
			t.Fatal(err)
		}
		if err := manager.ConfigureAdmissionModelForTest(em, name, org, overloaded); err != nil {
			t.Fatal(err)
		}
	}
	if err := manager.ConfigureAdmissionModelForTest(em, admissionTestModel, org, overloaded); err != nil {
		t.Fatal(err)
	}
	client := newRouteContextClient(control.URL)
	t.Cleanup(client.refreshes.Wait)
	return em, &admissionHarness{newRouterHandler(em, client), client}
}

func addAdmissionBackend(t *testing.T, em *manager.EnclaveManager, modelName string, backend http.Handler) string {
	t.Helper()
	server := httptest.NewUnstartedServer(backend)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{ecdsaCert(t)}}
	server.StartTLS()
	t.Cleanup(server.Close)
	fixture, err := manager.NewAdmissionManagerForTest([]byte(fmt.Sprintf("models:\n  %s: {repo: org/test}\n", modelName)), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fixture.Shutdown)
	if err := manager.InstallFakeEnclaveForTest(fixture, modelName, server); err != nil {
		t.Fatal(err)
	}
	model, _ := em.GetModel(modelName)
	installed, _ := fixture.GetModel(modelName)
	host := strings.TrimPrefix(server.URL, "https://")
	model.Enclaves[host] = installed.Enclaves[host]
	delete(installed.Enclaves, host)
	return host
}

// ecdsaCert mirrors real enclaves, whose fingerprinting only supports EC keys.
func ecdsaCert(t *testing.T) tls.Certificate {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestAdmissionHarnessOverloadRecovery(t *testing.T) {
	var backends atomic.Int64
	em, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"rate_limit":{"decision":"allowed","retry_after_seconds":0}}`)
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backends.Add(1)
		io.WriteString(w, `{}`)
	}), "", false)
	const unknownModel = "unknown-model"
	if err := manager.ConfigureAdmissionModelForTest(em, unknownModel, "", false); err == nil || !strings.Contains(err.Error(), unknownModel) {
		t.Fatalf("unconfigured model error = %v", err)
	}
	for _, overloaded := range []bool{true, false, true, false} {
		if err := manager.ConfigureAdmissionModelForTest(em, admissionTestModel, "", overloaded); err != nil {
			t.Fatal(err)
		}
		before := backends.Load()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, admissionRequest("/v1/chat/completions", `{"model":"gpt-oss-120b","messages":[]}`, "tk_test"))
		wantStatus, wantBackends := http.StatusOK, int64(1)
		if overloaded {
			wantStatus, wantBackends = http.StatusServiceUnavailable, 0
		}
		if rec.Code != wantStatus || backends.Load()-before != wantBackends {
			t.Fatalf("overloaded=%v: HTTP=%d backend calls=%d: %s", overloaded, rec.Code, backends.Load()-before, rec.Body.String())
		}
		model, _ := em.GetModel(admissionTestModel)
		_, _, policy := model.ReservationPools(manager.Caller{OrgID: ""})
		for host := range model.Enclaves {
			if got := testutil.ToFloat64(manager.BackendInflight.WithLabelValues(admissionTestModel, host)); got != 0 {
				t.Fatalf("completed or rejected request retained in-flight load: %v", got)
			}
			if configured := policy.Enabled(); configured != overloaded {
				t.Fatalf("overloaded=%v: thresholds configured=%v", overloaded, configured)
			}
			if !overloaded && testutil.ToFloat64(manager.BackendOverloaded.WithLabelValues(admissionTestModel, host)) != 0 {
				t.Fatal("healthy enclave still reports overload")
			}
		}
	}
}

func TestAdmissionHarnessConfiguredCacheRoute(t *testing.T) {
	previous := *cacheSaltEnabled
	*cacheSaltEnabled = true
	t.Cleanup(func() { *cacheSaltEnabled = previous })
	for _, mode := range []cacheroute.Mode{cacheroute.ModeShadow, cacheroute.ModeEnforced} {
		t.Run(string(mode), func(t *testing.T) {
			cfg := fmt.Sprintf("models:\n  %s:\n    repo: org/test\n    enclaves: [replica-a, replica-b]\n    cache_route: {mode: %s, min_prompt_bytes: 1}\n", admissionTestModel, mode)
			var admissions, backends atomic.Int64
			_, handler := newAdmissionHarnessWithConfig(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				admissions.Add(1)
				io.WriteString(w, `{"rate_limit":{"decision":"allowed","retry_after_seconds":0}}`)
			}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				backends.Add(1)
				io.WriteString(w, `{}`)
			}), "", false, []byte(cfg))
			keyed := cacheroute.RequestsTotal.WithLabelValues(admissionTestModel, string(cacheroute.OutcomeKeyed))
			failed := cacheroute.RequestsTotal.WithLabelValues(admissionTestModel, string(cacheroute.OutcomeError))
			warm := cacheroute.ReuseTotal.WithLabelValues(admissionTestModel, cacheroute.ReuseRepeatWarm)
			beforeKeyed, beforeFailed, beforeWarm := testutil.ToFloat64(keyed), testutil.ToFloat64(failed), testutil.ToFloat64(warm)
			const requests = 2
			for range requests {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, admissionRequest("/v1/chat/completions", `{"model":"gpt-oss-120b","messages":[{"role":"user","content":"hello"}]}`, "tk_test"))
				if rec.Code != http.StatusOK {
					t.Fatalf("cache-route dispatch: HTTP %d: %s", rec.Code, rec.Body.String())
				}
			}
			handler.client.refreshes.Wait()
			if admissions.Load() != requests || backends.Load() != requests {
				t.Fatalf("admissions=%d backends=%d", admissions.Load(), backends.Load())
			}
			if got := testutil.ToFloat64(keyed) - beforeKeyed; got != requests {
				t.Errorf("keyed dispatches=%v, want %d", got, requests)
			}
			if got := testutil.ToFloat64(failed) - beforeFailed; got != 0 {
				t.Errorf("recovered cache-route errors=%v", got)
			}
			if got := testutil.ToFloat64(warm) - beforeWarm; got != requests-1 {
				t.Errorf("warm repeats=%v, want %d", got, requests-1)
			}
		})
	}
}

// TestAdmissionHarnessKeysByConversation sends the turns of several
// conversations of one harness, whose tool definitions fill the prefix
// window, to an enforced model whose set has grown beyond one replica.
func TestAdmissionHarnessKeysByConversation(t *testing.T) {
	previous := *cacheSaltEnabled
	*cacheSaltEnabled = true
	t.Cleanup(func() { *cacheSaltEnabled = previous })
	cfg := fmt.Sprintf("models:\n  %s:\n    repo: org/test\n    enclaves: [replica-a, replica-b, replica-c]\n    cache_route: {mode: enforced, min_prompt_bytes: 1, split_threshold_rpm: 1, key_by_conversation: true}\n", admissionTestModel)
	var mu sync.Mutex
	replicas := map[string]map[string]bool{}
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct{ Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) == 0 {
			http.Error(w, "unexpected body", http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		conversation := body.Messages[0].Content
		if replicas[conversation] == nil {
			replicas[conversation] = map[string]bool{}
		}
		replicas[conversation][r.Host] = true
		io.WriteString(w, `{}`)
	})
	em, handler := newAdmissionHarnessWithConfig(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"rate_limit":{"decision":"allowed","retry_after_seconds":0}}`)
	}), backend, "", false, []byte(cfg))
	addAdmissionBackend(t, em, admissionTestModel, backend)
	addAdmissionBackend(t, em, admissionTestModel, backend)

	tools := fmt.Sprintf(`[{"type":"function","function":{"name":"f","description":%q}}]`, strings.Repeat("d", 2048))
	send := func(conversation string, turns int) {
		t.Helper()
		messages := fmt.Sprintf(`{"role":"user","content":%q}`, conversation) + strings.Repeat(`,{"role":"assistant","content":"answer"},{"role":"user","content":"more"}`, turns)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, admissionRequest("/v1/chat/completions", fmt.Sprintf(`{"model":"gpt-oss-120b","tools":%s,"messages":[%s]}`, tools, messages), "tk_test"))
		if rec.Code != http.StatusOK {
			t.Fatalf("conversation %s: HTTP %d: %s", conversation, rec.Code, rec.Body.String())
		}
	}
	const growing = "the set grows"
	for turns := range 3 {
		send(growing, turns)
	}
	const conversations = 16
	for i := range conversations {
		for turns := range 3 {
			send(fmt.Sprintf("conversation %d", i), turns)
		}
	}
	handler.client.refreshes.Wait()

	delete(replicas, growing)
	used := map[string]bool{}
	for conversation, hosts := range replicas {
		if len(hosts) != 1 {
			t.Errorf("%s was served by %d replicas, want one for all its turns", conversation, len(hosts))
		}
		for host := range hosts {
			used[host] = true
		}
	}
	if len(replicas) != conversations || len(used) < 2 {
		t.Fatalf("%d conversations served by %d replicas, want %d conversations spread over the set", len(replicas), len(used), conversations)
	}
}

// writeSignals reports each body write the router makes to the client.
type writeSignals struct {
	*httptest.ResponseRecorder
	wrote chan string
}

func (w *writeSignals) Write(b []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(b)
	w.wrote <- string(b)
	return n, err
}

// TestAdmissionHarnessCountsUnstartedPrompts follows the prompt work a
// replica holds for one streamed request of 4,000 bytes: from its dispatch
// to its first generated token, or to its end when it generates none.
func TestAdmissionHarnessCountsUnstartedPrompts(t *testing.T) {
	const promptTokens = 1000
	cfg := fmt.Sprintf("models:\n  %s:\n    repo: org/test\n    enclaves: [replica-a, replica-b]\n    cache_route: {mode: shadow, key_by_conversation: true, max_pending_prompt_tokens: 1000}\n", admissionTestModel)
	arrived, proceed := make(chan struct{}), make(chan struct{})
	var failing atomic.Bool
	em, handler := newAdmissionHarnessWithConfig(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"rate_limit":{"decision":"allowed","retry_after_seconds":0}}`)
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		<-proceed
		if failing.Load() {
			http.Error(w, "engine failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, token := range []string{"first", "second"} {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", token)
			w.(http.Flusher).Flush()
			<-proceed
		}
		io.WriteString(w, "data: [DONE]\n\n")
	}), "", false, []byte(cfg))
	// A failed check must not leave the backend waiting when its server closes.
	t.Cleanup(func() { close(proceed) })
	model, _ := em.GetModel(admissionTestModel)
	replica := func() cacheroute.Candidate { return model.CacheRoutePool().Candidates[0] }
	body := fmt.Sprintf(`{"model":"gpt-oss-120b","stream":true,"messages":[{"role":"user","content":%q}]}`, strings.Repeat("x", promptTokens*4))
	dispatch := func() (*writeSignals, chan struct{}) {
		t.Helper()
		client := &writeSignals{httptest.NewRecorder(), make(chan string, 16)}
		done := make(chan struct{})
		go func() {
			defer close(done)
			handler.ServeHTTP(client, admissionRequest("/v1/chat/completions", body, "tk_test"))
		}()
		<-arrived
		if got := replica().PendingTokens; got != promptTokens {
			t.Fatalf("a dispatched request with no token yet counts for %d pending prompt tokens, want %d", got, promptTokens)
		}
		return client, done
	}

	failing.Store(true)
	_, done := dispatch()
	proceed <- struct{}{}
	<-done
	if got := replica().PendingTokens; got != 0 {
		t.Fatalf("a request that ended without a token left %d pending prompt tokens", got)
	}

	failing.Store(false)
	client, done := dispatch()
	proceed <- struct{}{}
	// The second token leaves the backend once the client has the first, so
	// each comes in its own write, and the write that carries the second
	// starts after that of the first, with its first-token hook, has returned.
	for !strings.Contains(<-client.wrote, "first") {
	}
	proceed <- struct{}{}
	for !strings.Contains(<-client.wrote, "second") {
	}
	if got := replica(); got.PendingTokens != 0 || got.InFlight != 1 {
		t.Fatalf("after its first token an open stream must hold no pending prompt tokens: %d pending, %d in flight", got.PendingTokens, got.InFlight)
	}
	proceed <- struct{}{}
	<-done
	handler.client.refreshes.Wait()
}

// TestAdmissionHarnessBurstStaysWithinTheInFlightCap retries one request
// after a 502, then holds six requests of one conversation in flight,
// streamed and not, on a model of three replicas.
func TestAdmissionHarnessBurstStaysWithinTheInFlightCap(t *testing.T) {
	const requests, delta, promptTokens = 6, 1, 1000
	previous := *cacheSaltEnabled
	*cacheSaltEnabled = true
	t.Cleanup(func() { *cacheSaltEnabled = previous })
	cfg := fmt.Sprintf("models:\n  %s:\n    repo: org/test\n    enclaves: [replica-a, replica-b, replica-c]\n    cache_route: {mode: enforced, min_prompt_bytes: 1, key_by_conversation: true, max_inflight_delta: %d, max_pending_prompt_tokens: 1000}\n", admissionTestModel, delta)
	arrived, release := make(chan struct{}), make(chan struct{})
	var failing, held atomic.Bool
	var model *manager.Model
	load := func() (least, most, pending int) {
		least = requests
		for _, replica := range model.CacheRoutePool().Candidates {
			least, most, pending = min(least, replica.InFlight), max(most, replica.InFlight), pending+replica.PendingTokens
		}
		return least, most, pending
	}
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failing.CompareAndSwap(true, false) {
			http.Error(w, "engine unavailable", http.StatusBadGateway)
			return
		}
		if !held.Load() {
			if _, _, pending := load(); pending != 0 {
				t.Errorf("a request retried on another replica left %d pending prompt tokens on the one that failed", pending)
			}
		} else {
			arrived <- struct{}{}
			<-release
		}
		io.WriteString(w, `{}`)
	})
	em, handler := newAdmissionHarnessWithConfig(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"rate_limit":{"decision":"allowed","retry_after_seconds":0}}`)
	}), backend, "", false, []byte(cfg))
	addAdmissionBackend(t, em, admissionTestModel, backend)
	addAdmissionBackend(t, em, admissionTestModel, backend)
	model, _ = em.GetModel(admissionTestModel)
	request := func(streamed bool) *http.Request {
		body := fmt.Sprintf(`{"model":"gpt-oss-120b","stream":%t,"messages":[{"role":"user","content":%q}]}`, streamed, strings.Repeat("x", promptTokens*4))
		return admissionRequest("/v1/chat/completions", body, "tk_test")
	}

	failing.Store(true)
	retried := httptest.NewRecorder()
	handler.ServeHTTP(retried, request(true))
	if retried.Code != http.StatusOK || failing.Load() {
		t.Fatalf("the request was not retried on another replica: HTTP %d", retried.Code)
	}

	held.Store(true)
	releaseAll := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseAll)
	var done sync.WaitGroup
	for i := range requests {
		done.Add(1)
		go func() {
			defer done.Done()
			handler.ServeHTTP(httptest.NewRecorder(), request(i%2 == 0))
		}()
		<-arrived
	}
	if least, most, pending := load(); most-least > delta+1 || pending != requests*promptTokens {
		t.Fatalf("%d requests in flight: replicas between %d and %d deep, want within %d of each other; %d pending prompt tokens, want %d for each request, streamed or not", requests, least, most, delta+1, pending, promptTokens)
	}
	releaseAll()
	done.Wait()
	if _, most, pending := load(); most != 0 || pending != 0 {
		t.Fatalf("finished requests left %d in flight and %d pending prompt tokens", most, pending)
	}
	handler.client.refreshes.Wait()
}

func TestAdmissionHandlerUnknownModel(t *testing.T) {
	const unknownModel = "unknown-model"
	var admissions, backends atomic.Int64
	_, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		admissions.Add(1)
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backends.Add(1)
	}), "", false)
	rec := httptest.NewRecorder()
	body := fmt.Sprintf(`{"model":%q,"messages":[]}`, unknownModel)
	handler.ServeHTTP(rec, admissionRequest("/v1/chat/completions", body, "tk_test"))
	var envelope manager.ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusNotFound || envelope.Error.Code == nil || *envelope.Error.Code != manager.ErrCodeModelNotFound {
		t.Fatalf("unknown model: HTTP %d: %s", rec.Code, rec.Body.String())
	}
	if admissions.Load() != 0 || backends.Load() != 0 {
		t.Fatalf("unknown model reached admission/backend: %d/%d", admissions.Load(), backends.Load())
	}
}

func TestAdmissionHandlerMaxOutputTokensHeader(t *testing.T) {
	var admissions atomic.Int64
	forwarded := make(chan []byte, 1)
	_, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		admissions.Add(1)
		io.WriteString(w, `{"rate_limit":{"decision":"allowed","retry_after_seconds":0}}`)
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		forwarded <- data
		io.WriteString(w, `{}`)
	}), "", false)

	r := admissionRequest("/v1/chat/completions", `{"model":"gpt-oss-120b","messages":[]}`, "tk_test")
	r.Header.Set(manager.MaxOutputTokensRequestHeader, "0")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, r)
	handler.client.refreshes.Wait()
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid header: HTTP %d: %s", rec.Code, rec.Body.String())
	}
	if admissions.Load() != 0 || len(forwarded) != 0 {
		t.Fatalf("invalid header reached admission/backend: %d/%d", admissions.Load(), len(forwarded))
	}

	r = admissionRequest("/v1/chat/completions", `{"model":"gpt-oss-120b","messages":[],"max_tokens":4096}`, "tk_test")
	r.Header.Set(manager.MaxOutputTokensRequestHeader, "64")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(<-forwarded, &body); err != nil {
		t.Fatal(err)
	}
	if string(body["max_completion_tokens"]) != "64" {
		t.Fatalf("header limit not forwarded: max_completion_tokens=%s", body["max_completion_tokens"])
	}
	if _, kept := body["max_tokens"]; kept {
		t.Fatalf("body limit not replaced: max_tokens=%s", body["max_tokens"])
	}
}

func admissionRequest(path, body, key string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	return r
}

func TestAdmissionHandlerEntryPoints(t *testing.T) {
	const precisionSeed = "9007199254740993" // 2^53+1 cannot be represented by float64.
	var multipartBody bytes.Buffer
	mw := multipart.NewWriter(&multipartBody)
	mw.WriteField("model", "voxtral-small-24b")
	part, _ := mw.CreateFormFile("file", "audio.wav")
	part.Write([]byte("\x00\xffaudio"))
	mw.Close()
	cases := []struct {
		name, path, body, model, contentType string
		raw, upgrade                         bool
	}{
		{name: "chat", path: "/v1/chat/completions", body: `{"model":"gpt-oss-120b","priority":-99,"messages":[],"user_cache_secret":"secret","seed":` + precisionSeed + "}\n\t ", model: admissionTestModel},
		{name: "responses", path: "/v1/responses", body: `{"model":"gpt-oss-120b","priority":-99,"input":"hi","cache_salt":"client-chosen","user_cache_secret":"secret"}`, model: admissionTestModel},
		{name: "completions", path: "/v1/completions", body: `{"model":"gpt-oss-120b","priority":-99,"prompt":"hi","user_cache_secret":"secret"}`, model: admissionTestModel},
		{name: "auto", path: "/v1/chat/completions", body: `{"model":"auto","messages":[],"auto_model_options":{"intelligence":100},"user_cache_secret":"secret"}`, model: admissionTestModel},
		{name: "embeddings", path: "/v1/embeddings", body: `{"model":"nomic-embed-text","priority":-99,"input":"hi"}`, model: "nomic-embed-text"},
		{name: "speech default", path: "/v1/audio/speech", body: `{"input":"hi","priority":-99,"stream":true}` + "\n\t ", model: "qwen3-tts"},
		{name: "speech base transcript", path: "/v1/audio/speech", body: `{"model":"qwen3-tts-base","input":"hi","ref_audio":"data:audio/wav;base64,UklGRg==","ref_text":"reference speech","x_vector_only_mode":false}`, model: "qwen3-tts-base"},
		{name: "speech base x-vector", path: "/v1/audio/speech", body: `{"model":"qwen3-tts-base","input":"hi","ref_audio":"data:audio/wav;base64,UklGRg==","x_vector_only_mode":true}`, model: "qwen3-tts-base"},
		{name: "speech explicit", path: "/v1/audio/speech", body: `{"model":"gpt-oss-120b","input":"hi","seed":` + precisionSeed + `,"stream":true,"stream_options":{"include_usage":false},"cache_salt":"client-chosen","user_cache_secret":"secret"}`, model: admissionTestModel},
		{name: "transcription", path: "/v1/audio/transcriptions", body: multipartBody.String(), model: "voxtral-small-24b", contentType: mw.FormDataContentType(), raw: true},
		{name: "translation", path: "/v1/audio/translations", body: multipartBody.String(), model: "voxtral-small-24b", contentType: mw.FormDataContentType(), raw: true},
		{name: "file convert", path: "/v1/convert/file", body: "\x00\xfffile", model: "doc-upload", contentType: "application/octet-stream", raw: true},
		{name: "realtime", path: "/v1/realtime?model=gpt-oss-120b", model: admissionTestModel, upgrade: true},
		{name: "realtime default", path: "/v1/realtime?intent=transcription", model: "voxtral-mini-4b-realtime", upgrade: true},
		{name: "diarization", path: "/v1/audio/diarization?model=gpt-oss-120b", model: admissionTestModel, upgrade: true},
		{name: "diarization default", path: "/v1/audio/diarization", model: "nemotron-3-diarization", upgrade: true},
	}
	// Quota decisions and the configured priority are independent grants.
	for _, grant := range []struct{ decision, priority string }{
		{decisionAllowed, ""}, {decisionDemote, ""}, {decisionRejected, ""},
		{decisionAllowed, "-2"}, {decisionDemote, "-2"}, {decisionRejected, "-2"},
	} {
		decision := grant.decision
		t.Run(decision+"/priority="+grant.priority, func(t *testing.T) {
			var cpCalls, backendCalls atomic.Int64
			seen := make(chan admissionBackendRequest, len(cases))
			admissions := make(chan routeContextRequest, len(cases))
			_, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request routeContextRequest
				json.NewDecoder(r.Body).Decode(&request)
				if request.Model == "" {
					fmt.Fprintf(w, `{"org_id":%q}`, admissionTestOrg)
					return
				}
				admissions <- request
				cpCalls.Add(1)
				priority := ""
				if grant.priority != "" {
					priority = `,"priority":` + grant.priority
				}
				reason := ""
				if decision == decisionDemote || decision == decisionRejected {
					reason = rateReasonRequests
				}
				fmt.Fprintf(w, `{"org_id":%q%s,"rate_limit":{"decision":%q,"reason":%q,"retry_after_seconds":12}}`, admissionTestOrg, priority, decision, reason)
			}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				backendCalls.Add(1)
				data, _ := io.ReadAll(r.Body)
				seen <- admissionBackendRequest{r.URL.Path, data, r.Header.Clone(), r.ContentLength}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"result":"backend reached"}`)
			}), admissionTestOrg, false)
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					handler.warm("tk_test", tc.model)
					<-admissions
					beforeCP, beforeBackend := cpCalls.Load(), backendCalls.Load()
					r := admissionRequest(tc.path, tc.body, "tk_test")
					r.Header.Set("X-Tinfoil-Root-Request-Id", "client-chosen-id")
					r.Header.Set(manager.PriorityRequestHeader, "-99")
					if tc.contentType != "" {
						r.Header.Set("Content-Type", tc.contentType)
					}
					if tc.upgrade {
						r.Method = http.MethodGet
						r.Header.Set("Connection", "Upgrade")
						r.Header.Set("Upgrade", "websocket")
						r.Header.Del("Authorization")
						r.Header.Set("Sec-WebSocket-Protocol", "realtime, openai-insecure-api-key.tk_test")
					}
					rec := httptest.NewRecorder()
					handler.ServeHTTP(rec, r)
					handler.client.refreshes.Wait()
					wantStatus := 200
					if decision == decisionRejected {
						wantStatus = 429
					}
					if rec.Code != wantStatus {
						t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
					}
					if cpCalls.Load()-beforeCP != 1 {
						t.Fatalf("admission count = %d", cpCalls.Load()-beforeCP)
					}
					request := <-admissions
					if request.Model != tc.model || request.APIKey != "tk_test" {
						t.Fatalf("wrong admission: %+v", request)
					}
					if decision == decisionRejected {
						if backendCalls.Load() != beforeBackend || rec.Header().Get("Retry-After") != "12" {
							t.Fatal("rejection reached backend or lost retry hint: priority must not lift a quota")
						}
						return
					}
					if backendCalls.Load()-beforeBackend != 1 {
						t.Fatalf("backend count = %d", backendCalls.Load()-beforeBackend)
					}
					forwarded := <-seen
					if forwarded.header.Get("Authorization") != "Bearer tk_test" {
						t.Fatal("original auth lost")
					}
					if got := forwarded.header.Values(manager.ModelRequestHeader); len(got) != 1 || got[0] != tc.model {
						t.Fatalf("model header=%q, want %q", got, tc.model)
					}
					if (tc.upgrade || tc.raw) && len(forwarded.header.Values(manager.PriorityRequestHeader)) != 0 {
						t.Fatalf("the caller's priority header was forwarded: %v", forwarded.header)
					}
					if tc.upgrade {
						if forwarded.header.Get("Upgrade") != "websocket" || forwarded.header.Get("Sec-WebSocket-Protocol") != "realtime" {
							t.Fatalf("upgrade headers: %v", forwarded.header)
						}
						return
					}
					if tc.raw {
						if !bytes.Equal(forwarded.body, []byte(tc.body)) {
							t.Fatal("opaque body corrupted")
						}
						return
					}
					var body map[string]json.RawMessage
					if err := json.Unmarshal(forwarded.body, &body); err != nil {
						t.Fatal(err)
					}
					var sent map[string]json.RawMessage
					if err := json.Unmarshal([]byte(tc.body), &sent); err != nil {
						t.Fatal(err)
					}
					priority := ""
					if cacheSaltPaths[r.URL.Path] {
						// The configured priority wins over demotion.
						if grant.priority != "" {
							priority = grant.priority
						} else if decision == decisionDemote {
							priority = "1"
						}
					}
					if string(body["priority"]) != priority {
						t.Fatalf("priority=%s, want %q", body["priority"], priority)
					}
					if got := strings.Join(forwarded.header.Values(manager.PriorityRequestHeader), ","); got != priority {
						t.Fatalf("priority header=%q, want %q", got, priority)
					}
					if forwarded.contentLength != int64(len(forwarded.body)) {
						t.Fatal("wrong rewritten content length")
					}
					if _, hasModel := sent["model"]; hasModel && string(body["model"]) != fmt.Sprintf("%q", tc.model) {
						t.Fatalf("wrong forwarded model: %s", forwarded.body)
					}
					if !bytes.Equal(body["seed"], sent["seed"]) {
						t.Fatalf("seed precision lost: %s", forwarded.body)
					}
					if cacheSaltPaths[r.URL.Path] {
						if !bytes.Equal(body["user_cache_secret"], sent["user_cache_secret"]) {
							t.Errorf("cache secret changed: %s", forwarded.body)
						}
						if salt := sent["cache_salt"]; salt != nil && bytes.Equal(body["cache_salt"], salt) {
							t.Errorf("the caller's cache salt was forwarded: %s", forwarded.body)
						}
					}
					if r.URL.Path == "/v1/audio/speech" {
						for _, field := range []string{"cache_salt", "user_cache_secret"} {
							if _, exists := body[field]; exists {
								t.Errorf("speech forwarded %s: %s", field, forwarded.body)
							}
						}
						if !bytes.Equal(body["stream"], sent["stream"]) || !bytes.Equal(body["input"], sent["input"]) {
							t.Fatalf("speech content changed: %s", forwarded.body)
						}
						for _, field := range []string{"stream_options", "ref_audio", "ref_text", "x_vector_only_mode"} {
							if !bytes.Equal(body[field], sent[field]) {
								t.Fatalf("speech %s was injected or changed: %s", field, forwarded.body)
							}
						}
					}
				})
			}
		})
	}
}

func TestAdmissionHandlerSpeechBaseUnavailable(t *testing.T) {
	var backends atomic.Int64
	em, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"rate_limit":{"decision":"allowed","retry_after_seconds":0}}`)
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backends.Add(1)
		io.WriteString(w, `{}`)
	}), "", false)
	model, _ := em.GetModel("qwen3-tts-base")
	// The harness starts no enclave workers, so temporarily empty just the
	// Base pool while leaving the preset pool available.
	enclaves := model.Enclaves
	model.Enclaves = nil
	t.Cleanup(func() { model.Enclaves = enclaves })

	unavailableBefore := testutil.ToFloat64(manager.ModelUnavailableTotal.WithLabelValues("qwen3-tts-base"))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, admissionRequest("/v1/audio/speech", `{"model":"qwen3-tts-base","input":"hi"}`, "tk_test"))
	if got := testutil.ToFloat64(manager.ModelUnavailableTotal.WithLabelValues("qwen3-tts-base")) - unavailableBefore; got != 1 {
		t.Errorf("model unavailable count = %v, want 1", got)
	}
	var envelope manager.ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusServiceUnavailable || envelope.Error.Code == nil || *envelope.Error.Code != manager.ErrCodeModelUnavailable {
		t.Fatalf("empty Base pool: HTTP %d: %s", rec.Code, rec.Body.String())
	}
	if backends.Load() != 0 {
		t.Fatal("unavailable Base request fell back to another backend")
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, admissionRequest("/v1/audio/speech", `{"input":"hi"}`, "tk_test"))
	if rec.Code != http.StatusOK || backends.Load() != 1 {
		t.Fatalf("preset default unavailable: HTTP %d, backend calls=%d: %s", rec.Code, backends.Load(), rec.Body.String())
	}
}

func TestAdmissionHandlerRejectsMalformedJSON(t *testing.T) {
	_, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("malformed JSON reached admission")
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("malformed JSON reached a backend")
	}), "", false)
	for _, path := range []string{"/v1/chat/completions", "/v1/audio/speech"} {
		for _, body := range []string{
			"", "not json", "null", "[]", "42", `{`,
			`{"model":"gpt-oss-120b"}}`,
			`{"model":"gpt-oss-120b"}]`,
			`{"model":"gpt-oss-120b"} {}`,
			`{"model":"gpt-oss-120b"} x`,
		} {
			t.Run(path+"/"+body, func(t *testing.T) {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, admissionRequest(path, body, "tk_test"))
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
				}
			})
		}
	}
}

func TestAdmissionHandlerRejectsBeforePreprocessing(t *testing.T) {
	var backendCalls, cpCalls atomic.Int64
	_, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cpCalls.Add(1)
		io.WriteString(w, `{"rate_limit":{"decision":"rejected","reason":"tokens","retry_after_seconds":9}}`)
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { backendCalls.Add(1) }), "", false)
	handler.warm("tk_test", admissionTestModel)
	cpCalls.Store(0)
	for _, body := range []string{
		`{"model":"gpt-oss-120b","input":[{"role":"user","content":[{"type":"input_file","filename":"test.pdf","file_data":"data:application/pdf;base64,JVBERi0="}]}]}`,
		`{"model":"gpt-oss-120b","input":"hi","tools":[{"type":"web_search"}]}`,
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, admissionRequest("/v1/responses", body, "tk_test"))
		if rec.Code != 429 {
			t.Fatalf("reject HTTP %d: %s", rec.Code, rec.Body.String())
		}
	}
	handler.client.refreshes.Wait()
	if backendCalls.Load() != 0 || cpCalls.Load() != 2 {
		t.Fatalf("preprocessing after rejection: backend=%d cp=%d", backendCalls.Load(), cpCalls.Load())
	}
}

// The backend fixture accepts the shaped token to test forwarding, not JWT
// verification. Downstream rejection is tested separately below.
func TestAdmissionHandlerJWTClassificationAndMissingAuth(t *testing.T) {
	var cpCalls, backendCalls atomic.Int64
	_, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cpCalls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendCalls.Add(1)
		if r.Header.Get("Authorization") == "" {
			t.Error("auth stripped")
		}
		if jwtSubject(manager.BearerToken(r.Header.Get("Authorization"))) == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"count":7,"result":"ok"}`)
	}), "", false)
	jwt := accessTokenForTest(`{"alg":"EdDSA","typ":"at+jwt"}`, `{"sub":"user_test"}`)
	for _, path := range []string{"/v1/chat/completions", chatInputTokensPath, responsesInputTokensPath, "/v1/audio/speech"} {
		for range 3 {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, admissionRequest(path, `{"model":"gpt-oss-120b","messages":[],"input":"hi"}`, jwt))
			if rec.Code != 200 {
				t.Fatalf("JWT HTTP %d: %s", rec.Code, rec.Body.String())
			}
		}
	}
	if cpCalls.Load() != 0 || backendCalls.Load() != 12 {
		t.Fatalf("JWT admission calls=%d backends=%d", cpCalls.Load(), backendCalls.Load())
	}
	for _, key := range []string{"", "opaque", accessTokenForTest(`{"typ":"JWT"}`, `{"sub":"user"}`), "a.b.c", jwt + "!"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, admissionRequest("/v1/chat/completions", `{"model":"gpt-oss-120b","messages":[]}`, key))
		if rec.Code != 401 {
			t.Fatalf("invalid auth accepted: %d", rec.Code)
		}
	}
	handler.client.refreshes.Wait()
	if backendCalls.Load() != 16 || cpCalls.Load() != 4 {
		t.Fatalf("invalid auth bypass: backend=%d cp=%d", backendCalls.Load(), cpCalls.Load())
	}
	for _, key := range []string{"opaque", accessTokenForTest(`{"typ":"JWT"}`, `{"sub":"user"}`), "a.b.c", jwt + "!"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, admissionRequest("/v1/chat/completions", `{"model":"gpt-oss-120b","messages":[]}`, key))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("cached credential denial lost: %d", rec.Code)
		}
	}
	handler.client.refreshes.Wait()
	if backendCalls.Load() != 16 || cpCalls.Load() != 8 {
		t.Fatalf("cached denial dispatch: backend=%d cp=%d", backendCalls.Load(), cpCalls.Load())
	}
}

func TestAdmissionHandlerMetadataOnly(t *testing.T) {
	var calls atomic.Int64
	em, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		if _, ok := req["model"]; ok {
			t.Error("input tokens consumed admission")
		}
		fmt.Fprintf(w, `{"user_id":%q}`, admissionTestUser)
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != tokenizePath {
			t.Errorf("unexpected backend path %s", r.URL.Path)
		}
		io.WriteString(w, `{"count":7}`)
	}), admissionTestOrg, false)
	replaceWithUserReservations(t, em, admissionTestUser)
	for _, path := range []string{chatInputTokensPath, responsesInputTokensPath} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, admissionRequest(path, `{"model":"auto","messages":[],"input":"hi"}`, "tk_test"))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"input_tokens":7`) {
			t.Fatalf("metadata count: %d %s", rec.Code, rec.Body.String())
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("metadata calls=%d", calls.Load())
	}
}

func TestAdmissionHandlerReservedOnly(t *testing.T) {
	const testKey = "tk_reserved_test"
	for _, tc := range []struct {
		name, org, warmOrg, user, warmUser    string
		auto, shared, unreserved, jwt, outage bool
		refresh, userReservation              bool
		denial, status                        int
		wantMetadata, wantAdmissions          int64
	}{
		{name: "personal user reservation", userReservation: true, user: admissionTestUser, status: http.StatusOK, wantMetadata: 1, wantAdmissions: 1},
		{name: "other user", userReservation: true, user: "user_other", status: http.StatusServiceUnavailable, wantMetadata: 1, wantAdmissions: 1},
		{name: "unverified JWT user", userReservation: true, jwt: true, status: http.StatusServiceUnavailable},
		{name: "warm user outage", userReservation: true, warmUser: admissionTestUser, outage: true, status: http.StatusOK, wantAdmissions: 1},
		{name: "auto user reservation", userReservation: true, user: admissionTestUser, auto: true, status: http.StatusOK, wantMetadata: 1, wantAdmissions: 1},
		{name: "auto refreshed user", userReservation: true, user: admissionTestUser, warmUser: "user_other", auto: true, refresh: true, status: http.StatusOK, wantAdmissions: 1},
		{name: "auto authoritative empty user", userReservation: true, warmUser: admissionTestUser, auto: true, refresh: true, status: http.StatusServiceUnavailable},
		{name: "cold owner", org: admissionTestOrg, status: http.StatusOK, wantMetadata: 1, wantAdmissions: 1},
		{name: "other organization", org: "org_other", status: http.StatusServiceUnavailable, wantMetadata: 1, wantAdmissions: 1},
		{name: "personal key", status: http.StatusServiceUnavailable, wantMetadata: 1, wantAdmissions: 1},
		{name: "unverified JWT organization", jwt: true, status: http.StatusServiceUnavailable},
		{name: "cold outage", org: admissionTestOrg, outage: true, status: http.StatusServiceUnavailable, wantMetadata: 1, wantAdmissions: 1},
		{name: "warm outage", org: admissionTestOrg, warmOrg: admissionTestOrg, outage: true, status: http.StatusOK, wantAdmissions: 1},
		{name: "metadata denial", org: admissionTestOrg, denial: http.StatusForbidden, status: http.StatusForbidden, wantMetadata: 1, wantAdmissions: 1},
		{name: "auto owner", org: admissionTestOrg, auto: true, status: http.StatusOK, wantMetadata: 1, wantAdmissions: 1},
		{name: "auto refreshed organization", org: admissionTestOrg, warmOrg: "org_other", auto: true, refresh: true, status: http.StatusOK, wantAdmissions: 1},
		{name: "auto warm outage", org: admissionTestOrg, warmOrg: admissionTestOrg, auto: true, outage: true, status: http.StatusOK, wantAdmissions: 1},
		{name: "auto authoritative empty organization", warmOrg: admissionTestOrg, auto: true, refresh: true, status: http.StatusServiceUnavailable},
		{name: "auto retries denial", warmOrg: admissionTestOrg, auto: true, refresh: true, denial: http.StatusForbidden, status: http.StatusForbidden, wantAdmissions: 1},
		{name: "auto other organization", org: "org_other", auto: true, status: http.StatusServiceUnavailable, wantMetadata: 1},
		{name: "auto shared", org: "org_other", shared: true, auto: true, status: http.StatusOK, wantMetadata: 1, wantAdmissions: 1},
		{name: "auto owner shared spill", org: admissionTestOrg, shared: true, auto: true, status: http.StatusOK, wantMetadata: 1, wantAdmissions: 1},
		{name: "auto unreserved", unreserved: true, auto: true, status: http.StatusOK, wantAdmissions: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var metadata, admissions, backends atomic.Int64
			var fail, warming atomic.Bool
			metadataStarted := make(chan struct{})
			var metadataOnce sync.Once
			reservationOrg := admissionTestOrg
			if tc.shared || tc.unreserved {
				reservationOrg = ""
			}
			em, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req routeContextRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				if req.Model == "" {
					metadata.Add(1)
					metadataOnce.Do(func() { close(metadataStarted) })
				} else {
					admissions.Add(1)
					if req.Model != admissionTestModel {
						t.Errorf("admitted model = %q", req.Model)
					}
					if tc.wantMetadata != 0 && !warming.Load() {
						select {
						case <-metadataStarted:
						case <-r.Context().Done():
							return
						}
					}
				}
				if tc.denial != 0 && !warming.Load() {
					w.WriteHeader(tc.denial)
					return
				}
				if fail.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				org, user := tc.org, tc.user
				if warming.Load() {
					org, user = tc.warmOrg, tc.warmUser
				}
				fmt.Fprintf(w, `{"org_id":%q,"user_id":%q,"rate_limit":{"decision":"allowed","retry_after_seconds":0}}`, org, user)
			}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				backends.Add(1)
				io.WriteString(w, `{}`)
			}), reservationOrg, false)
			if tc.userReservation {
				replaceWithUserReservations(t, em, admissionTestUser)
			}
			if tc.shared {
				const reservedHost = "reserved.example.com"
				model, _ := em.GetModel(admissionTestModel)
				hosts := []string{reservedHost}
				for host := range model.Enclaves {
					hosts = append(hosts, host)
				}
				reservations := []config.ReservationConfig{{OrgIDs: []string{admissionTestOrg}, Enclaves: []string{reservedHost}}}
				if err := manager.ConfigureReservationsForTest(em, admissionTestModel, reservations, hosts); err != nil {
					t.Fatal(err)
				}
			}
			if tc.warmOrg != "" || tc.warmUser != "" {
				warming.Store(true)
				handler.warm(testKey, admissionTestModel)
				warming.Store(false)
				if tc.refresh {
					handler.warm(testKey, admissionTestModel)
				}
				admissions.Store(0)
			}
			fail.Store(tc.outage)
			key := testKey
			if tc.jwt {
				key = accessTokenForTest(`{"alg":"EdDSA","typ":"at+jwt"}`, `{"sub":"`+admissionTestUser+`","user_id":"`+admissionTestUser+`","org_id":"`+admissionTestOrg+`"}`)
			}
			model := admissionTestModel
			if tc.auto {
				model = "auto"
			}
			rec := httptest.NewRecorder()
			req := admissionRequest("/v1/chat/completions", fmt.Sprintf(`{"model":%q,"messages":[],"user":%q,"user_id":%q}`, model, admissionTestUser, admissionTestUser), key)
			req.Header.Set("X-Tinfoil-User-ID", admissionTestUser)
			handler.ServeHTTP(rec, req)
			handler.client.refreshes.Wait()
			wantBackends := int64(0)
			if tc.status == http.StatusOK {
				wantBackends = 1
			}
			if rec.Code != tc.status || backends.Load() != wantBackends {
				t.Fatalf("HTTP=%d backend calls=%d: %s", rec.Code, backends.Load(), rec.Body.String())
			}
			if metadata.Load() != tc.wantMetadata || admissions.Load() != tc.wantAdmissions {
				t.Fatalf("metadata calls=%d admission calls=%d", metadata.Load(), admissions.Load())
			}
		})
	}
}

func TestAdmissionHandlerUserReservationPrecedence(t *testing.T) {
	const testKey = "tk_precedence_test"
	for _, requestedModel := range []string{admissionTestModel, "auto"} {
		t.Run(requestedModel, func(t *testing.T) {
			var userCalls, orgCalls atomic.Int64
			em, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"org_id":%q,"user_id":%q,"rate_limit":{"decision":"allowed","retry_after_seconds":0}}`, admissionTestOrg, admissionTestUser)
			}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				userCalls.Add(1)
				io.WriteString(w, `{"pool":"user"}`)
			}), "", false)
			model, _ := em.GetModel(admissionTestModel)
			var userHost string
			for host := range model.Enclaves {
				userHost = host
			}
			orgHost := addAdmissionBackend(t, em, admissionTestModel, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				orgCalls.Add(1)
				io.WriteString(w, `{"pool":"org"}`)
			}))
			reservations := []config.ReservationConfig{
				{OrgIDs: []string{admissionTestOrg}, Enclaves: []string{orgHost}},
				{UserIDs: []string{admissionTestUser}, Enclaves: []string{userHost}},
			}
			if err := manager.ConfigureReservationsForTest(em, admissionTestModel, reservations, []string{userHost, orgHost}); err != nil {
				t.Fatal(err)
			}
			handler.warm(testKey, admissionTestModel)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, admissionRequest("/v1/chat/completions", fmt.Sprintf(`{"model":%q,"messages":[]}`, requestedModel), testKey))
			handler.client.refreshes.Wait()
			if recorder.Code != http.StatusOK || recorder.Header().Get("Tinfoil-Enclave") != userHost || recorder.Body.String() != `{"pool":"user"}` || userCalls.Load() != 1 || orgCalls.Load() != 0 {
				t.Fatalf("HTTP=%d user calls=%d org calls=%d headers=%v body=%s", recorder.Code, userCalls.Load(), orgCalls.Load(), recorder.Header(), recorder.Body.String())
			}
		})
	}
}

// TestAdmissionHandlerOverloadPriority pins that only the configured priority
// admits a caller through backend overload: the quota decision never does.
func TestAdmissionHandlerOverloadPriority(t *testing.T) {
	for _, tc := range []struct {
		decision, priority string
		status             int
	}{
		{decisionAllowed, "", 503}, {decisionDemote, "", 503},
		{decisionAllowed, `,"priority":-1`, 200}, {decisionDemote, `,"priority":-1`, 200},
		{decisionAllowed, `,"priority":0`, 200},
	} {
		t.Run(tc.decision+tc.priority, func(t *testing.T) {
			var calls atomic.Int64
			em, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reason := ""
				if tc.decision == decisionDemote {
					reason = rateReasonRequests
				}
				fmt.Fprintf(w, `{"rate_limit":{"decision":%q,"reason":%q,"retry_after_seconds":0}%s}`, tc.decision, reason, tc.priority)
			}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); io.WriteString(w, `{}`) }), "", true)
			handler.warm("tk_test", admissionTestModel)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, admissionRequest("/v1/chat/completions", `{"model":"gpt-oss-120b","messages":[]}`, "tk_test"))
			if rec.Code != tc.status {
				t.Fatalf("overload priority: HTTP %d: %s", rec.Code, rec.Body.String())
			}
			if tc.status == 503 && (calls.Load() != 0 || !strings.Contains(rec.Body.String(), "server_is_overloaded")) {
				t.Fatal("overload protection lost")
			}
			if tc.status == 200 && calls.Load() != 1 {
				t.Fatal("priority caller did not reach backend")
			}
			model, _ := em.GetModel(admissionTestModel)
			for _, replica := range model.CacheRoutePool().Candidates {
				if replica.InFlight != 0 {
					t.Fatal("priority or rejected request retained in-flight load")
				}
			}
		})
	}
}

func TestAdmissionHandlerFileAndToolDispatchCountOnce(t *testing.T) {
	for _, caller := range []manager.Caller{{OrgID: admissionTestOrg}, {UserID: admissionTestUser}} {
		t.Run(caller.OrgID+caller.UserID, func(t *testing.T) {
			testAdmissionHandlerFileAndToolDispatchCountOnce(t, caller)
		})
	}
}

func testAdmissionHandlerFileAndToolDispatchCountOnce(t *testing.T, caller manager.Caller) {
	var cpCalls, conversions, modelCalls, toolCalls atomic.Int64
	var orderMu sync.Mutex
	var order []string
	record := func(event string) { orderMu.Lock(); order = append(order, event); orderMu.Unlock() }
	server := mcp.NewServer(&mcp.Implementation{Name: "admission-tools", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "search"}, func(ctx context.Context, req *mcp.CallToolRequest, args struct {
		Query string `json:"query"`
	}) (*mcp.CallToolResult, any, error) {
		toolCalls.Add(1)
		record("tool")
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "search result"}}}, nil, nil
	})
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true})
	em, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cpCalls.Add(1)
		var req routeContextRequest
		json.NewDecoder(r.Body).Decode(&req)
		if req.Model != admissionTestModel {
			t.Errorf("counted internal model: %q", req.Model)
		}
		fmt.Fprintf(w, `{"org_id":%q,"user_id":%q,"rate_limit":{"decision":"allowed","retry_after_seconds":0}}`, caller.OrgID, caller.UserID)
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" {
			mcpHandler.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/convert/file" {
			conversions.Add(1)
			record("convert")
			io.WriteString(w, `{"document":{"md_content":"converted document"}}`)
			return
		}
		modelCalls.Add(1)
		record("model")
		data, _ := io.ReadAll(r.Body)
		if !bytes.Contains(data, []byte("converted document")) {
			t.Error("model ran before file conversion")
		}
		if modelCalls.Load() == 1 {
			io.WriteString(w, `{"id":"first","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"router_search","arguments":"{\"query\":\"hello\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
		} else {
			io.WriteString(w, `{"id":"last","choices":[{"index":0,"message":{"role":"assistant","content":"final answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`)
		}
	}), admissionTestOrg, false)
	if caller.UserID != "" {
		replaceWithUserReservations(t, em, caller.UserID)
	}
	key := "tk_test"
	handler.warm(key, admissionTestModel)
	cpCalls.Store(0)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, admissionRequest("/v1/chat/completions", `{"model":"gpt-oss-120b","messages":[{"role":"user","content":[{"type":"file","file":{"filename":"test.pdf","file_data":"data:application/pdf;base64,JVBERi0="}}]}],"web_search_options":{}}`, key))
	handler.client.refreshes.Wait()
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "final answer") {
		t.Fatalf("tool loop HTTP %d: %s", rec.Code, rec.Body.String())
	}
	if cpCalls.Load() != 1 || conversions.Load() != 1 || modelCalls.Load() != 2 || toolCalls.Load() != 1 {
		t.Fatalf("calls cp=%d files=%d models=%d tools=%d", cpCalls.Load(), conversions.Load(), modelCalls.Load(), toolCalls.Load())
	}
	for _, name := range []string{admissionTestModel, "doc-upload", "websearch"} {
		model, _ := em.GetModel(name)
		for _, replica := range model.CacheRoutePool().Candidates {
			if replica.InFlight != 0 {
				t.Errorf("%s retained in-flight load after completion", name)
			}
		}
	}
	orderMu.Lock()
	defer orderMu.Unlock()
	wantOrder := "convert,model,tool,model"
	if strings.Join(order, ",") != wantOrder {
		t.Fatalf("dispatch order: %v", order)
	}
}

func TestAdmissionHandlerSharedDecisions(t *testing.T) {
	var mu sync.Mutex
	counts := map[string]int{}
	tokensUsed := 0
	var calls, backends atomic.Int64
	control := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req routeContextRequest
		json.NewDecoder(r.Body).Decode(&req)
		if req.APIKey != "tk_account_a" && req.APIKey != "tk_account_b" {
			t.Error("unexpected account credential")
		}
		mu.Lock()
		defer mu.Unlock()
		counts[req.Model]++
		decision, reason := decisionAllowed, ""
		if counts[req.Model] == 2 {
			decision, reason = decisionDemote, rateReasonRequests
		}
		if counts[req.Model] > 2 {
			decision, reason = decisionRejected, rateReasonRequests
		}
		if tokensUsed >= 100 {
			decision, reason = decisionRejected, rateReasonTokens
		}
		fmt.Fprintf(w, `{"rate_limit":{"decision":%q,"reason":%q,"retry_after_seconds":10,"requests":{"limit":2,"used":%d},"tokens":{"limit":100,"used":%d}}}`, decision, reason, counts[req.Model], tokensUsed)
	})
	em, first := newAdmissionHarness(t, control, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backends.Add(1)
		io.Copy(w, r.Body)
	}), "", false)
	secondControl := httptest.NewServer(control)
	defer secondControl.Close()
	secondClient := newRouteContextClient(secondControl.URL)
	defer secondClient.refreshes.Wait()
	second := &admissionHarness{newRouterHandler(em, secondClient), secondClient}
	for i, tc := range []struct {
		handler     *admissionHarness
		key, model  string
		status      int
		message     string
		latchTokens bool
	}{
		{first, "tk_account_a", admissionTestModel, 200, "", false},
		{second, "tk_account_b", admissionTestModel, 200, "", false},
		{second, "tk_account_b", admissionTestModel, 200, `"priority":1`, false},
		{second, "tk_account_b", admissionTestModel, 429, "for requests", false},
		{first, "tk_account_a", admissionTestModel, 200, "", false},
		{first, "tk_account_a", admissionTestModel, 429, "for requests", false},
		{second, "tk_account_a", "nomic-embed-text", 200, "", false},
		{second, "tk_account_a", "nomic-embed-text", 200, "", true},
		{second, "tk_account_a", "nomic-embed-text", 429, "for tokens", false},
	} {
		if tc.latchTokens {
			mu.Lock()
			tokensUsed = 100
			mu.Unlock()
		}
		rec := httptest.NewRecorder()
		body := fmt.Sprintf(`{"model":%q,"messages":[]}`, tc.model)
		tc.handler.ServeHTTP(rec, admissionRequest("/v1/chat/completions", body, tc.key))
		tc.handler.client.refreshes.Wait()
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.message) {
			t.Fatalf("request %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	if calls.Load() != 9 || backends.Load() != 6 {
		t.Fatalf("cached admission accounting: CP=%d backend=%d", calls.Load(), backends.Load())
	}
}

func TestAdmissionHandlerJWTBypassDoesNotOverrideDownstreamRejection(t *testing.T) {
	forged := accessTokenForTest(`{"alg":"EdDSA","typ":"at+jwt"}`, `{"sub":"claimed-user"}`)
	var lookups, downstream atomic.Int64
	_, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lookups.Add(1)
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downstream.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+forged {
			t.Error("downstream did not receive original unverified token")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":{"message":"Invalid JWT signature","type":"authentication_error"}}`)
	}), "", false)
	for _, path := range []string{"/v1/chat/completions", chatInputTokensPath} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, admissionRequest(path, `{"model":"gpt-oss-120b","messages":[]}`, forged))
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "Invalid JWT signature") {
			t.Fatalf("downstream rejection overridden: %d %s", rec.Code, rec.Body.String())
		}
	}
	if lookups.Load() != 0 || downstream.Load() != 2 {
		t.Fatalf("quota bypass/verification hop: lookups=%d downstream=%d", lookups.Load(), downstream.Load())
	}
}

func TestAdmissionHandlerRealtimeUpgrade(t *testing.T) {
	var calls atomic.Int64
	_, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"rate_limit":{"decision":"allowed","retry_after_seconds":0}}`)
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		io.WriteString(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\nready")
		rw.Flush()
		payload := make([]byte, 4)
		if _, err := io.ReadFull(rw, payload); err != nil {
			t.Error(err)
			return
		}
		if string(payload) != "ping" {
			t.Errorf("upgrade data=%q", payload)
		}
		io.WriteString(rw, "pong")
		rw.Flush()
	}), "", false)
	router := httptest.NewServer(handler)
	defer router.Close()
	r, _ := http.NewRequest(http.MethodGet, router.URL+"/v1/realtime?model="+admissionTestModel, nil)
	r.Header.Set("Authorization", "Bearer tk_test")
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := &http.Client{}
	resp, err := client.Do(r.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 101 {
		t.Fatalf("upgrade HTTP %d", resp.StatusCode)
	}
	ready := make([]byte, 5)
	if _, err := io.ReadFull(resp.Body, ready); err != nil || string(ready) != "ready" {
		t.Fatalf("upgrade read: %q %v", ready, err)
	}
	writer, ok := resp.Body.(io.Writer)
	if !ok {
		t.Fatal("upgraded connection is not writable")
	}
	if _, err := io.WriteString(writer, "ping"); err != nil {
		t.Fatal(err)
	}
	pong := make([]byte, 4)
	if _, err := io.ReadFull(resp.Body, pong); err != nil || string(pong) != "pong" {
		t.Fatalf("upgrade roundtrip: %q %v", pong, err)
	}
	handler.client.refreshes.Wait()
	if calls.Load() != 1 {
		t.Fatalf("upgrade admission calls=%d", calls.Load())
	}
}

func TestAdmissionHandlerFailuresAndEmptyOrg(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		upstream, want int
		reserved       bool
	}{
		{"unauthorized", `{"error":"invalid key"}`, 401, 401, false},
		{"payment", `{"error":"payment required"}`, 402, 402, false},
		{"forbidden", `{"error":"forbidden"}`, 403, 403, false},
		{"outage", `{}`, 500, 200, false},
		{"missing decision", `{}`, 200, 200, false},
		{"invalid decision", `{"rate_limit":{"decision":"other","retry_after_seconds":0}}`, 200, 200, false},
		{"negative retry", `{"rate_limit":{"decision":"rejected","retry_after_seconds":-1}}`, 200, 200, false},
		{"empty org", `{"rate_limit":{"decision":"allowed","retry_after_seconds":0}}`, 200, 503, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls, backends atomic.Int64
			org := ""
			if tc.reserved {
				org = admissionTestOrg
			}
			_, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.upstream)
				io.WriteString(w, tc.response)
			}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				backends.Add(1)
				io.WriteString(w, `{}`)
			}), org, false)
			handler.warm("tk_test", admissionTestModel)
			calls.Store(0)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, admissionRequest("/v1/chat/completions", `{"model":"gpt-oss-120b","messages":[]}`, "tk_test"))
			handler.client.refreshes.Wait()
			// A lookup the control plane could not answer admits the request
			// to the shared pool; only its verdicts stop it short of a backend.
			wantBackends := int64(0)
			if tc.want == http.StatusOK {
				wantBackends = 1
			}
			if rec.Code != tc.want || calls.Load() != 1 || backends.Load() != wantBackends {
				t.Fatalf("failure dispatch: HTTP=%d CP=%d backend=%d %s", rec.Code, calls.Load(), backends.Load(), rec.Body.String())
			}
		})
	}
}

func TestAdmissionHandlerConcurrentRequests(t *testing.T) {
	const requests = 32
	var calls, backends atomic.Int64
	_, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"rate_limit":{"decision":"allowed","retry_after_seconds":0}}`)
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backends.Add(1)
		io.WriteString(w, `{}`)
	}), "", false)
	var wg sync.WaitGroup
	for range requests {
		wg.Go(func() {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, admissionRequest("/v1/chat/completions", `{"model":"gpt-oss-120b","messages":[]}`, "tk_test"))
			if rec.Code != http.StatusOK {
				t.Errorf("concurrent admission: HTTP %d: %s", rec.Code, rec.Body.String())
			}
		})
	}
	wg.Wait()
	handler.client.refreshes.Wait()
	if calls.Load() != requests || backends.Load() != requests {
		t.Fatalf("concurrent admission calls=%d backend=%d, want %d each", calls.Load(), backends.Load(), requests)
	}
}

func TestAdmissionHandlerDoesNotWaitForControlPlane(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	_, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		close(started)
		select {
		case <-release:
			io.WriteString(w, cachedRejectedResponse)
		case <-r.Context().Done():
			t.Error("inference waited for the control-plane timeout")
		}
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"result":"inference completed"}`)
	}), "", false)
	releaseResponse := sync.OnceFunc(func() { close(release) })
	defer releaseResponse()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, admissionRequest("/v1/chat/completions", `{"model":"gpt-oss-120b","messages":[]}`, "tk_test"))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "inference completed") {
		t.Fatalf("cold-cache inference: HTTP %d %s", rec.Code, rec.Body.String())
	}
	select {
	case <-started:
	case <-time.After(5 * routeContextLookupTimeout):
		t.Fatal("request did not refresh admission")
	}
	releaseResponse()
	handler.client.refreshes.Wait()
	got, err := handler.client.cache.get(routeContextKey("tk_test", admissionTestModel))
	if err != nil || got.RateLimit == nil || got.RateLimit.Decision != decisionRejected {
		t.Fatalf("background verdict not cached: %+v %v", got, err)
	}
}

func TestAdmissionHandlerMetadataFailures(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var calls, backends atomic.Int64
			_, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var req map[string]any
				json.NewDecoder(r.Body).Decode(&req)
				if _, ok := req["model"]; ok {
					t.Error("metadata failure retried as admission")
				}
				w.WriteHeader(status)
			}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				backends.Add(1)
				io.WriteString(w, `{"count":1}`)
			}), "", false)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, admissionRequest(chatInputTokensPath, `{"model":"gpt-oss-120b","messages":[]}`, "tk_test"))
			// A control plane outage on the metadata lookup still counts
			// tokens; only credential denials stop the request.
			want, wantBackends := status, int64(0)
			if status == http.StatusInternalServerError {
				want, wantBackends = http.StatusOK, 1
			}
			if rec.Code != want || calls.Load() != 1 || backends.Load() != wantBackends {
				t.Fatalf("metadata failure: HTTP=%d CP=%d backend=%d: %s", rec.Code, calls.Load(), backends.Load(), rec.Body.String())
			}
		})
	}
}

func TestAdmissionHandlerQuotaDenial(t *testing.T) {
	for _, tc := range quotaRetryAfterCases {
		t.Run(tc.name, func(t *testing.T) {
			var calls, backends atomic.Int64
			_, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				for _, value := range tc.values {
					w.Header().Add("Retry-After", value)
				}
				w.WriteHeader(http.StatusTooManyRequests)
				io.WriteString(w, quotaDenialTestBody)
			}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { backends.Add(1) }), "", false)
			handler.warm("tk_test", admissionTestModel)
			calls.Store(0)
			for _, path := range []string{"/v1/chat/completions", chatInputTokensPath} {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, admissionRequest(path, `{"model":"gpt-oss-120b","messages":[]}`, "tk_test"))
				assertQuotaDenial(t, rec, tc.want)
			}
			handler.client.refreshes.Wait()
			if calls.Load() != 2 || backends.Load() != 0 {
				t.Fatalf("quota denial dispatch: CP=%d backend=%d", calls.Load(), backends.Load())
			}
		})
	}
}

func TestMCPDoesNotImplicitlySelectModel(t *testing.T) {
	_, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("MCP request reached admission")
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("MCP request reached a backend")
	}), "", false)
	for _, host := range []string{"inference.tinfoil.sh", "websearch.inference.tinfoil.sh", "code-execution.inference.tinfoil.sh"} {
		t.Run(host, func(t *testing.T) {
			req := admissionRequest("/mcp", `{"jsonrpc":"2.0","method":"tools/list","id":1}`, "tk_test")
			req.Host = host
			req.Header.Set("X-Forwarded-Host", host)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("MCP without a model: HTTP %d: %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestModelHostHeaderIsIgnored(t *testing.T) {
	var admissions atomic.Int64
	_, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request routeContextRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		if request.Model != admissionTestModel {
			t.Errorf("host label selected the model: %+v", request)
		}
		admissions.Add(1)
		if _, err := io.WriteString(w, `{"rate_limit":{"decision":"allowed","retry_after_seconds":0}}`); err != nil {
			t.Error(err)
		}
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), "", false)

	// A model label in the forwarded host must not select the model: only
	// the body does, and a body without one is rejected the same way.
	withHost := func(r *http.Request) *http.Request {
		r.Header.Set("X-Forwarded-Host", "nomic-embed-text.localhost")
		return r
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, withHost(admissionRequest("/v1/chat/completions", `{"model":"gpt-oss-120b","messages":[]}`, "tk_test")))
	if rec.Code != http.StatusOK {
		t.Fatalf("host-labelled chat: HTTP %d: %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, withHost(admissionRequest("/v1/chat/completions", `{"messages":[]}`, "tk_test")))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("host label supplied a missing model: HTTP %d: %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, withHost(httptest.NewRequest(http.MethodGet, "/health", nil)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"ok"`) {
		t.Fatalf("host-labelled health: HTTP %d: %s", rec.Code, rec.Body.String())
	}
	handler.client.refreshes.Wait()
	if admissions.Load() != 1 {
		t.Fatalf("admissions = %d, want 1", admissions.Load())
	}
}

func TestAdmissionHandlerCompletionCountHeader(t *testing.T) {
	tests := []struct {
		name      string
		count     string
		body      string
		status    int
		wantCount string
	}{
		{"overrides hidden count with both headers", "1", `{"model":"gpt-oss-120b","messages":[],"n":3,"max_tokens":4096}`, http.StatusOK, "1"},
		{"allows multiple choices", "3", `{"model":"gpt-oss-120b","messages":[],"n":1}`, http.StatusOK, "3"},
		{"invalid count rejected before admission", "0", `{"model":"gpt-oss-120b","messages":[]}`, http.StatusBadRequest, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var admissions atomic.Int64
			forwarded := make(chan []byte, 1)
			_, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				admissions.Add(1)
				io.WriteString(w, `{"rate_limit":{"decision":"allowed","retry_after_seconds":0}}`)
			}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				forwarded <- data
				io.WriteString(w, `{}`)
			}), "", false)
			r := admissionRequest("/v1/chat/completions", tt.body, "tk_test")
			r.Header.Set(manager.CompletionCountRequestHeader, tt.count)
			r.Header.Set(manager.MaxOutputTokensRequestHeader, "8")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)
			handler.client.refreshes.Wait()
			if rec.Code != tt.status {
				t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
			}
			if tt.status != http.StatusOK {
				if admissions.Load() != 0 || len(forwarded) != 0 {
					t.Fatal("invalid request reached admission/backend")
				}
				return
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(<-forwarded, &body); err != nil {
				t.Fatal(err)
			}
			if string(body["n"]) != tt.wantCount || string(body["max_completion_tokens"]) != "8" {
				t.Fatalf("limits not enforced: n=%s, max_completion_tokens=%s", body["n"], body["max_completion_tokens"])
			}
			if _, present := body["max_tokens"]; present {
				t.Fatal("old body token cap forwarded")
			}
		})
	}
}

func replaceWithUserReservations(t *testing.T, em *manager.EnclaveManager, user string) {
	t.Helper()
	for name, model := range em.Models() {
		hosts := make([]string, 0, len(model.Enclaves))
		for host := range model.Enclaves {
			hosts = append(hosts, host)
		}
		if err := manager.ConfigureReservationsForTest(em, name, []config.ReservationConfig{{UserIDs: []string{user}, Enclaves: hosts}}, hosts); err != nil {
			t.Fatal(err)
		}
	}
}
