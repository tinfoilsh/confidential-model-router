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

func TestMaxDispatchUsesReservationAndReleasesRejectedPrompt(t *testing.T) {
	old := *usageReporterSecret
	*usageReporterSecret = "test-secret"
	t.Cleanup(func() { *usageReporterSecret = old })
	var reservations, calls atomic.Int64
	events := make(chan usagereporting.Event, 2)
	em, handler := newAdmissionHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case maxReservationPath:
			reservations.Add(1)
			io.WriteString(w, `{"token":"reserved-dispatch"}`)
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
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer reserved-dispatch" || r.Header.Get(manager.PriorityRequestHeader) != "2" {
			t.Error("model received the wrong credential or priority")
		}
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":{"message":"invalid input"}}`)
	}), "", false)
	flush := manager.EnableBillingForTest(em)
	token := accessTokenForTest(`{"typ":"at+jwt"}`, `{"sub":"user","plan":"max"}`)
	for _, count := range []string{"2", "1"} {
		rec := httptest.NewRecorder()
		req := admissionRequest("/v1/chat/completions", `{"model":"gpt-oss-120b","messages":[],"priority":-1}`, token)
		req.Header.Set(manager.CompletionCountRequestHeader, count)
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("unexpected response %d", rec.Code)
		}
	}
	flush()
	if reservations.Load() != 1 || calls.Load() != 1 || len(events) != 1 {
		t.Fatalf("reservations=%d dispatches=%d events=%d", reservations.Load(), calls.Load(), len(events))
	}
	if event := <-events; event.APIKey != "reserved-dispatch" || event.Attributes["max_rejected"] != "true" || event.CustomerRequests != 0 {
		t.Error("missing release for rejected prompt")
	}
}
