package subscription

import (
	"context"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	usagereporting "github.com/tinfoilsh/usage-reporting-go"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestAdmissionRefusesPlaintextToRemoteHosts(t *testing.T) {
	client := Client{BaseURL: "http://example.invalid", Transport: transport(func(req *http.Request) (*http.Response, error) {
		t.Fatal("sent a credential over plaintext")
		return nil, nil
	})}
	if resp, err := client.Admit(t.Context(), "test-token"); err == nil || resp != nil {
		t.Fatal("expected a plaintext admission error")
	}
	if resp, err := client.AdmitTokenize(t.Context(), "test-token"); err == nil || resp != nil {
		t.Fatal("expected a plaintext tokenize admission error")
	}
}

func TestAdmitTokenizeSignsTokenizeFlag(t *testing.T) {
	client := Client{BaseURL: "https://example.invalid", ReporterID: "router", Secret: "test-only"}
	client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		r.Body.Close()
		id, ts, nonce, sig, headerErr := usagereporting.HeaderValues(r.Header)
		if err != nil || headerErr != nil || id != client.ReporterID || r.Method != http.MethodPost ||
			r.URL.Path != AdmitPath || !usagereporting.VerifyBatch(r.Method, r.URL.Path, id, ts, nonce, body, client.Secret, sig) ||
			string(body) != `{"token":"test-token","tokenize":true}` {
			t.Fatalf("unexpected signed tokenize admission: path=%s body=%s", r.URL.Path, string(body))
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	resp, err := client.AdmitTokenize(t.Context(), "test-token")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

func TestLeaseLifetime(t *testing.T) {
	for _, tc := range []struct {
		name     string
		statuses []int
		lost     bool
	}{
		{"client cancels", nil, false},
		{"renewal recovers", []int{503, 204, 503}, false},
		{"lost slot", []int{409}, true},
		{"unavailable", []int{503, 503}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var renewals, releases int
				client := Client{BaseURL: "https://example.invalid", ReporterID: "router", Secret: "test-only"}
				client.Transport = transport(func(r *http.Request) (*http.Response, error) {
					body, err := io.ReadAll(r.Body)
					r.Body.Close()
					id, ts, nonce, sig, headerErr := usagereporting.HeaderValues(r.Header)
					if err != nil || headerErr != nil || id != client.ReporterID || r.Method != http.MethodPost ||
						!usagereporting.VerifyBatch(r.Method, r.URL.Path, id, ts, nonce, body, client.Secret, sig) ||
						string(body) != `{"lease_id":"slot"}` || r.Context().Err() != nil {
						t.Error("invalid signed slot update")
					}
					status := http.StatusNoContent
					switch r.URL.Path {
					case "/api/internal/usage-reports/agents/renew":
						status = tc.statuses[renewals]
						renewals++
					case "/api/internal/usage-reports/agents/release":
						releases++
					default:
						t.Errorf("unexpected path %q", r.URL.Path)
					}
					return &http.Response{StatusCode: status, Body: http.NoBody}, nil
				})
				parent, cancel := context.WithCancel(t.Context())
				defer cancel()
				ctx, finish := client.Hold(parent, "slot", func(error) {})
				synctest.Wait()
				for i := range tc.statuses {
					<-time.After(time.Minute)
					synctest.Wait()
					if (ctx.Err() != nil) != (tc.lost && i == len(tc.statuses)-1) {
						t.Errorf("unexpected cancellation state after renewal %d", i+1)
					}
				}
				cancel()
				finish()
				if renewals != len(tc.statuses) || releases != 1 {
					t.Fatalf("renewals=%d releases=%d", renewals, releases)
				}
			})
		})
	}
}
