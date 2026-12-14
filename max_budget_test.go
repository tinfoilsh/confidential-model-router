package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	usagereporting "github.com/tinfoilsh/usage-reporting-go"
)

func TestMaxBudgetExchangesCredentialOrRefuses(t *testing.T) {
	old := *usageReporterSecret
	*usageReporterSecret = "test-secret"
	t.Cleanup(func() { *usageReporterSecret = old })
	for _, status := range []int{http.StatusOK, http.StatusTooManyRequests, http.StatusInternalServerError} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			id, ts, nonce, sig, headerErr := usagereporting.HeaderValues(r.Header)
			if err != nil || headerErr != nil || r.URL.Path != maxReservationPath ||
				!usagereporting.VerifyBatch(r.Method, r.URL.Path, id, ts, nonce, body, *usageReporterSecret, sig) {
				t.Error("invalid signed reservation")
			}
			if string(body) != `{"token":"client","model":"gpt-oss-120b","tools":false}` {
				t.Error("unexpected reservation fields")
			}
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(status)
			io.WriteString(w, `{"token":"dispatch"}`)
		}))
		t.Cleanup(server.Close)
		client := newRouteContextClient(server.URL)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.Header.Set("Authorization", "Bearer client")
		w := httptest.NewRecorder()
		allowed := client.reserveMax(w, req, "gpt-oss-120b", false)
		if allowed != (status == http.StatusOK) || allowed != (req.Header.Get("Authorization") == "Bearer dispatch") {
			t.Fatalf("status %d: unexpected admission %v", status, allowed)
		}
		if status == http.StatusTooManyRequests && (w.Code != status || w.Header().Get("Retry-After") != "30") {
			t.Fatal("lost retry information")
		}
		if status == http.StatusInternalServerError && w.Code != http.StatusServiceUnavailable {
			t.Fatalf("unavailable reservation returned HTTP %d", w.Code)
		}
	}
}
