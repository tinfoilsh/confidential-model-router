//go:build localharness

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/tinfoilsh/confidential-model-router/manager"
	usagereporting "github.com/tinfoilsh/usage-reporting-go"
)

func TestMaxRequestDispatchesWithAdmittedCredential(t *testing.T) {
	old := *usageReporterSecret
	*usageReporterSecret = "test-secret"
	t.Cleanup(func() { *usageReporterSecret = old })
	var admissions, conversions, calls atomic.Int64
	events := make(chan usagereporting.Event, 2)
	em, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case maxAdmissionPath:
			admissions.Add(1)
			io.WriteString(w, `{"token":"max-dispatch"}`)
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
		if r.Header.Get("Authorization") != "Bearer max-dispatch" {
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
	token := accessTokenForTest(`{"typ":"at+jwt"}`, `{"sub":"user","plan":"max"}`)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, admissionRequest("/v1/chat/completions", `{"model":"gpt-oss-120b","messages":[{"role":"user","content":[{"type":"file","file":{"filename":"test.pdf","file_data":"data:application/pdf;base64,JVBERi0="}}]}],"priority":-1}`, token))
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected response %d: %s", rec.Code, rec.Body.String())
	}
	flush()
	if admissions.Load() != 1 || conversions.Load() != 1 || calls.Load() != 1 || len(events) != 1 {
		t.Fatalf("admissions=%d conversions=%d dispatches=%d events=%d", admissions.Load(), conversions.Load(), calls.Load(), len(events))
	}
	if event := <-events; event.APIKey != "max-dispatch" {
		t.Error("usage was reported under the client's credential")
	}
}
