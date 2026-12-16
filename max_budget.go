package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tinfoilsh/confidential-model-router/manager"
	usagereporting "github.com/tinfoilsh/usage-reporting-go"
)

const (
	maxAdmissionPath    = "/api/internal/usage-reports/max/admit"
	maxAdmissionTimeout = 5 * time.Second
)

// A Max bearer is not a model credential. The control plane replaces it with
// one while the subscriber is under every usage limit, so the answer is never
// cached or reused.
func (c *routeContextClient) admitMax(ctx context.Context, headers http.Header) *routeContextError {
	fail := func() *routeContextError {
		return &routeContextError{apiError: manager.ErrServer.WithStatus(http.StatusServiceUnavailable).WithMessage("Could not check Max usage. Please retry.")}
	}
	if c == nil || c.httpClient == nil || *usageReporterSecret == "" {
		return fail()
	}
	body, err := json.Marshal(struct {
		Token string `json:"token"`
	}{manager.BearerToken(headers.Get("Authorization"))})
	if err != nil {
		return fail()
	}
	ctx, cancel := context.WithTimeout(ctx, maxAdmissionTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.endpoint, routeContextPath)+maxAdmissionPath, bytes.NewReader(body))
	if err != nil {
		return fail()
	}
	req.GetBody = nil
	nonce := rand.Text()
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(usagereporting.HeaderReporterID, *usageReporterID)
	req.Header.Set(usagereporting.HeaderTimestamp, ts)
	req.Header.Set(usagereporting.HeaderNonce, nonce)
	req.Header.Set(usagereporting.HeaderSignature, usagereporting.SignBatch(req.Method, req.URL.Path, *usageReporterID, ts, nonce, body, *usageReporterSecret))
	client := *c.httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return fail()
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		denial := &routeContextError{apiError: manager.ErrRateLimited.WithMessage("Tinfoil Max allowance reached. Check usage in Billing.")}
		if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds > 0 {
			denial.retryAfter = strconv.Itoa(seconds)
		}
		return denial
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusBadRequest:
		return &routeContextError{apiError: manager.ErrInvalidRequest.WithStatus(resp.StatusCode).WithMessage("Max access is unavailable for this request.")}
	case http.StatusOK:
		var grant struct {
			Token string `json:"token"`
		}
		if json.NewDecoder(io.LimitReader(resp.Body, routeContextResponseLimit)).Decode(&grant) != nil || grant.Token == "" {
			return fail()
		}
		headers.Set("Authorization", "Bearer "+grant.Token)
		return nil
	default:
		return fail()
	}
}
