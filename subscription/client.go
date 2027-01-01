// Package subscription handles signed subscription admission and the lifetime
// of an admitted request across all of its upstream calls.
package subscription

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	usagereporting "github.com/tinfoilsh/usage-reporting-go"
)

const (
	AdmitPath     = usagereporting.IngestionPath + "/agents/admit"
	renewPath     = usagereporting.IngestionPath + "/agents/renew"
	releasePath   = usagereporting.IngestionPath + "/agents/release"
	callTimeout   = 5 * time.Second
	renewInterval = time.Minute
	// Stop before the three-minute lease expires, allowing one transient failure.
	maxRenewFailures = 2
)

type Client struct {
	BaseURL    string
	ReporterID string
	Secret     string
	Transport  http.RoundTripper
}

type Grant struct {
	Token   string `json:"token"`
	LeaseID string `json:"lease_id"`
}

func (c Client) post(ctx context.Context, path string, payload any) (*http.Response, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.BaseURL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	// Local test servers use literal loopback addresses. A debug configuration
	// must still protect credentials sent to any remote host.
	local := req.URL.Scheme == "http" && net.ParseIP(req.URL.Hostname()).IsLoopback()
	if !local && (req.URL.Scheme != "https" || req.URL.Hostname() == "") {
		return nil, errors.New("subscription admission requires HTTPS")
	}
	req.GetBody = nil
	nonce, ts := rand.Text(), time.Now().UTC().Format(time.RFC3339Nano)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(usagereporting.HeaderReporterID, c.ReporterID)
	req.Header.Set(usagereporting.HeaderTimestamp, ts)
	req.Header.Set(usagereporting.HeaderNonce, nonce)
	req.Header.Set(usagereporting.HeaderSignature, usagereporting.SignBatch(req.Method, req.URL.Path, c.ReporterID, ts, nonce, body, c.Secret))
	client := http.Client{Transport: c.Transport, Timeout: callTimeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return client.Do(req)
}

// Admit advertises lease support inside the signed payload. A grant without
// a lease is also valid, including for first-party Chat.
func (c Client) Admit(ctx context.Context, token string) (*http.Response, error) {
	return c.post(ctx, AdmitPath, struct {
		Token string `json:"token"`
		Lease bool   `json:"lease"`
	}{token, true})
}

// AdmitTokenize exchanges a subscription bearer for a short-lived tokenizer
// credential without claiming an inference slot or incrementing RPM.
func (c Client) AdmitTokenize(ctx context.Context, token string) (*http.Response, error) {
	return c.post(ctx, AdmitPath, struct {
		Token    string `json:"token"`
		Tokenize bool   `json:"tokenize"`
	}{token, true})
}

func (c Client) update(ctx context.Context, path, id string) (int, error) {
	resp, err := c.post(ctx, path, struct {
		ID string `json:"lease_id"`
	}{id})
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return resp.StatusCode, fmt.Errorf("subscription lease: HTTP %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}

// Hold cancels the upstream request if the slot is lost. Call finish after
// the upstream body closes, including when the caller has disconnected.
func (c Client) Hold(parent context.Context, id string, report func(error)) (context.Context, func()) {
	if id == "" {
		return parent, func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		timer := time.NewTicker(renewInterval)
		defer timer.Stop()
		failures := 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				status, err := c.update(ctx, renewPath, id)
				if err == nil {
					failures = 0
					continue
				}
				if ctx.Err() != nil {
					return
				}
				report(err)
				failures++
				if status == http.StatusConflict || failures >= maxRenewFailures {
					cancel()
					return
				}
			}
		}
	}()
	return ctx, func() {
		cancel()
		<-done
		if _, err := c.update(context.Background(), releasePath, id); err != nil {
			report(err)
		}
	}
}
