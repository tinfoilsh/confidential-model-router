//go:build localharness

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tinfoilsh/confidential-model-router/manager"
	usagereporting "github.com/tinfoilsh/usage-reporting-go"
)

func TestAgentInputTokensExchangesBeforeTokenizing(t *testing.T) {
	old := *usageReporterSecret
	*usageReporterSecret = "test-secret"
	t.Cleanup(func() { *usageReporterSecret = old })
	var calls, releases atomic.Int64
	var exhausted atomic.Bool
	_, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == usagereporting.IngestionPath+"/agents/release" {
			releases.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path != agentAdmissionPath {
			t.Errorf("unexpected lookup %s", r.URL.Path)
		}
		var payload struct {
			Token    string `json:"token"`
			Tokenize bool   `json:"tokenize"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || !payload.Tokenize || payload.Token == "" {
			t.Errorf("expected tokenize admission payload, got %+v (err=%v)", payload, err)
		}
		if exhausted.Load() {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		io.WriteString(w, `{"token":"model-credential"}`)
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != tokenizePath || r.Header.Get("Authorization") != "Bearer model-credential" {
			t.Error("tokenizer did not receive the model credential")
		}
		io.WriteString(w, `{"count":17}`)
	}), "", false)
	token := accessTokenForTest(`{"typ":"at+jwt"}`, `{"sub":"user","plan":"agent_plan","aud":"https://inference.tinfoil.sh/agents"}`)
	count := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, admissionRequest(path, `{"model":"gpt-oss-120b","messages":[],"input":"hello"}`, token))
		return rec
	}
	for _, path := range []string{chatInputTokensPath, responsesInputTokensPath} {
		if rec := count(path); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"input_tokens":17`) {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
	exhausted.Store(true)
	if rec := count(chatInputTokensPath); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "60" || calls.Load() != 2 || releases.Load() != 0 {
		t.Fatalf("denial: %d %v, tokenizer calls: %d", rec.Code, rec.Header(), calls.Load())
	}
}

func TestAgentRequestDispatchesWithAdmittedCredential(t *testing.T) {
	old := *usageReporterSecret
	*usageReporterSecret = "test-secret"
	t.Cleanup(func() { *usageReporterSecret = old })
	var admissions, conversions, calls, releases atomic.Int64
	events := make(chan usagereporting.Event, 2)
	em, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case agentAdmissionPath:
			admissions.Add(1)
			io.WriteString(w, `{"token":"agent-dispatch","lease_id":"model-request"}`)
		case usagereporting.IngestionPath + "/agents/release":
			releases.Add(1)
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != `{"lease_id":"model-request"}` || calls.Load() != 1 {
				t.Error("slot was not held until the final dispatch")
			}
			w.WriteHeader(http.StatusNoContent)
		case usagereporting.IngestionPath:
			var batch usagereporting.Batch
			if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
				t.Error(err)
			}
			for _, event := range batch.Events {
				events <- event
			}
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer agent-dispatch" {
			t.Errorf("%s received the client's credential", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/convert/file" {
			conversions.Add(1)
			io.WriteString(w, `{"document":{"md_content":"converted document"}}`)
			return
		}
		calls.Add(1)
		if r.Header.Get(manager.PriorityRequestHeader) != "2" {
			t.Error("model received the wrong priority")
		}
		io.WriteString(w, `{"id":"answer","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`)
	}), "", false)
	flush := manager.EnableBillingForTest(em)
	token := accessTokenForTest(`{"typ":"at+jwt"}`, `{"sub":"user","plan":"agent_plan"}`)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, admissionRequest("/v1/chat/completions", `{"model":"gpt-oss-120b","messages":[{"role":"user","content":[{"type":"file","file":{"filename":"test.pdf","file_data":"data:application/pdf;base64,JVBERi0="}}]}],"priority":-1}`, token))
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected response %d: %s", rec.Code, rec.Body.String())
	}
	flush()
	if admissions.Load() != 1 || conversions.Load() != 1 || calls.Load() != 1 || releases.Load() != 1 || len(events) != 1 {
		t.Fatalf("admissions=%d conversions=%d dispatches=%d events=%d", admissions.Load(), conversions.Load(), calls.Load(), len(events))
	}
	if event := <-events; event.APIKey != "agent-dispatch" {
		t.Error("usage was reported under the client's credential")
	}
}
