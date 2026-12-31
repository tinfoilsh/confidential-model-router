package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tinfoilsh/confidential-model-router/manager"
	"github.com/tinfoilsh/confidential-model-router/subscription"
	usagereporting "github.com/tinfoilsh/usage-reporting-go"
)

const agentAdmissionPath = subscription.AdmitPath

func TestFormatAgentAllowanceMessage(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name         string
		denial       planAllowanceDenial
		retrySeconds int
		want         string
	}{
		{
			name:         "agent concurrency uses the admission message",
			denial:       planAllowanceDenial{Limit: "concurrency", Message: "All agent slots are in use."},
			retrySeconds: 5,
			want:         "All agent slots are in use.",
		},
		{
			name: "session reset within 24 hours",
			denial: planAllowanceDenial{
				Limit:    "session",
				ResetsAt: now.Add(2*time.Hour + 15*time.Minute),
				PlanName: "Tinfoil Pro",
			},
			want: "Tinfoil Pro session allowance reached. Resets in 2h 15m (2026-12-25 14:15 UTC). Check usage in Billing.",
		},
		{
			name: "daily reset with fallback plan name",
			denial: planAllowanceDenial{
				Limit:    "day",
				ResetsAt: now.Add(45 * time.Minute),
			},
			want: "Tinfoil subscription daily allowance reached. Resets in 45m (2026-12-25 12:45 UTC). Check usage in Billing.",
		},
		{
			name: "monthly reset beyond 24 hours",
			denial: planAllowanceDenial{
				Limit:    "month",
				ResetsAt: time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC),
				PlanName: "Tinfoil Ultra",
			},
			want: "Tinfoil Ultra monthly allowance reached. Resets on 2027-01-15 00:00 UTC. Check usage in Billing.",
		},
		{
			name:         "retry-after fallback without resets_at",
			denial:       planAllowanceDenial{Limit: "session", PlanName: "Tinfoil Pro"},
			retrySeconds: 90,
			want:         "Tinfoil Pro session allowance reached. Resets in 2m. Check usage in Billing.",
		},
		{
			name:   "no reset info",
			denial: planAllowanceDenial{},
			want:   "Tinfoil subscription allowance reached. Check usage in Billing.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatPlanAllowanceMessage(tc.denial, tc.retrySeconds, now); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAgentBudget429IncludesResetTime(t *testing.T) {
	old := *usageReporterSecret
	*usageReporterSecret = "test-secret"
	t.Cleanup(func() { *usageReporterSecret = old })

	resetsAt := time.Now().UTC().Add(3 * time.Hour).Truncate(time.Minute)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "10800")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"limit":"day","plan_name":"Tinfoil Pro","resets_at":"`+resetsAt.Format(time.RFC3339)+`"}`)
	}))
	t.Cleanup(server.Close)

	client := newRouteContextClient(server.URL)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer client")
	w := httptest.NewRecorder()
	_, _, denial := client.admitAgent(req.Context(), req.Header)
	if denial == nil {
		t.Fatal("expected rate limit denial")
	}
	denial.write(w)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "10800" {
		t.Fatalf("unexpected status %d headers %v", w.Code, w.Header())
	}
	body := w.Body.String()
	wantTimestamp := resetsAt.Format(resetTimestampLayout)
	if !strings.Contains(body, "Tinfoil Pro daily allowance reached.") || !strings.Contains(body, wantTimestamp) {
		t.Fatalf("expected reset time %q in error body, got %s", wantTimestamp, body)
	}
}

func TestAgentBudgetExchangesCredentialOrRefuses(t *testing.T) {
	old := *usageReporterSecret
	*usageReporterSecret = "test-secret"
	t.Cleanup(func() { *usageReporterSecret = old })
	for _, status := range []int{http.StatusOK, http.StatusTooManyRequests, http.StatusInternalServerError} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			id, ts, nonce, sig, headerErr := usagereporting.HeaderValues(r.Header)
			if err != nil || headerErr != nil || r.URL.Path != agentAdmissionPath ||
				!usagereporting.VerifyBatch(r.Method, r.URL.Path, id, ts, nonce, body, *usageReporterSecret, sig) {
				t.Error("invalid signed admission")
			}
			if string(body) != `{"token":"client","lease":true}` {
				t.Error("unexpected admission fields")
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
		_, finish, denial := client.admitAgent(req.Context(), req.Header)
		if finish != nil {
			finish()
		}
		if denial != nil {
			denial.write(w)
		}
		allowed := denial == nil
		if allowed != (status == http.StatusOK) || allowed != (req.Header.Get("Authorization") == "Bearer dispatch") {
			t.Fatalf("status %d: unexpected admission %v", status, allowed)
		}
		if status == http.StatusTooManyRequests && (w.Code != status || w.Header().Get("Retry-After") != "30") {
			t.Fatal("lost retry information")
		}
		if status == http.StatusInternalServerError && w.Code != http.StatusServiceUnavailable {
			t.Fatalf("unavailable admission returned HTTP %d", w.Code)
		}
	}
}

func TestAgentBudgetRelaysAuthAndEntitlementErrors(t *testing.T) {
	old := *usageReporterSecret
	*usageReporterSecret = "test-secret"
	t.Cleanup(func() { *usageReporterSecret = old })

	cases := []struct {
		name        string
		status      int
		upstream    string
		wantStatus  int
		wantType    string
		wantCode    string
		wantMessage string
	}{
		{
			name:        "expired access token preserves token_expired",
			status:      http.StatusUnauthorized,
			upstream:    `{"error":{"message":"Access token expired. Refresh your session and retry.","type":"authentication_error","code":"token_expired"}}`,
			wantStatus:  http.StatusUnauthorized,
			wantType:    manager.ErrTypeAuthentication,
			wantCode:    "token_expired",
			wantMessage: "Access token expired. Refresh your session and retry.",
		},
		{
			name:        "bad request relays structured error",
			status:      http.StatusBadRequest,
			upstream:    `{"error":{"message":"Invalid subscription token payload.","type":"invalid_request_error","code":"invalid_token"}}`,
			wantStatus:  http.StatusBadRequest,
			wantType:    manager.ErrTypeInvalidRequest,
			wantCode:    "invalid_token",
			wantMessage: "Invalid subscription token payload.",
		},
		{
			name:        "structured forbidden response relays subscription denial",
			status:      http.StatusForbidden,
			upstream:    `{"error":{"message":"Subscription access is unavailable for this request.","type":"invalid_request_error"}}`,
			wantStatus:  http.StatusForbidden,
			wantType:    manager.ErrTypeInvalidRequest,
			wantMessage: "Subscription access is unavailable for this request.",
		},
		{
			name:        "unstructured 4xx fails as retryable 503",
			status:      http.StatusUnauthorized,
			upstream:    "",
			wantStatus:  http.StatusServiceUnavailable,
			wantType:    manager.ErrTypeServer,
			wantMessage: "Could not check subscription usage. Please retry.",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.upstream != "" {
					w.Header().Set("Content-Type", "application/json")
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.upstream)
			}))
			t.Cleanup(server.Close)

			client := newRouteContextClient(server.URL)
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			req.Header.Set("Authorization", "Bearer client")
			w := httptest.NewRecorder()
			_, _, denial := client.admitAgent(req.Context(), req.Header)
			if denial == nil {
				t.Fatal("expected admission denial")
			}
			denial.write(w)
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", w.Code, tc.wantStatus)
			}
			var envelope manager.ErrorEnvelope
			if err := json.NewDecoder(w.Body).Decode(&envelope); err != nil {
				t.Fatalf("decode error body: %v", err)
			}
			if envelope.Error.Message != tc.wantMessage || envelope.Error.Type != tc.wantType {
				t.Fatalf("got %+v, want message=%q type=%q", envelope.Error, tc.wantMessage, tc.wantType)
			}
			var gotCode string
			if envelope.Error.Code != nil {
				gotCode = *envelope.Error.Code
			}
			if gotCode != tc.wantCode {
				t.Fatalf("code = %q, want %q", gotCode, tc.wantCode)
			}
		})
	}
}
