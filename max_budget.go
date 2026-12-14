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
	maxReservationPath    = "/api/internal/usage-reports/max/reserve"
	maxReservationTimeout = 5 * time.Second
	maxToolOutputTokens   = 65536
)

// Each reservation covers one prompt and one completion per generation.
// Local function tools still run in the caller and need only one pass.
func boundMaxGeneration(path string, body map[string]any, tools bool) bool {
	for _, field := range []string{"n", "best_of"} {
		if value := body[field]; value != nil && value != json.Number("1") && value != int64(1) {
			return false
		}
	}
	if path == "/v1/completions" {
		if _, ok := body["prompt"].(string); !ok {
			return false
		}
	}
	if !tools {
		return true
	}
	fields := maxOutputTokensFields[path]
	if len(fields) == 0 {
		return false
	}
	limit := int64(maxToolOutputTokens)
	for _, field := range fields {
		if value := body[field]; value != nil {
			var n int64
			switch raw := value.(type) {
			case json.Number:
				v, err := raw.Int64()
				if err != nil {
					return false
				}
				n = v
			case int64:
				n = raw
			default:
				return false
			}
			if n <= 0 {
				return false
			}
			limit = min(limit, n)
		}
		delete(body, field)
	}
	body[fields[0]] = limit
	return true
}

// A positive reservation is never cached or reused. The replacement token's
// signed jti binds the usage report to the hold on the subscriber's allowance.
func (c *routeContextClient) reserveMax(w http.ResponseWriter, r *http.Request, model string, tools bool) bool {
	fail := func() bool {
		writeError(w, manager.ErrServer.WithStatus(http.StatusServiceUnavailable).WithMessage("Could not check Max usage. Please retry."))
		return false
	}
	if c == nil || c.httpClient == nil || *usageReporterSecret == "" {
		return fail()
	}
	body, err := json.Marshal(struct {
		Token string `json:"token"`
		Model string `json:"model"`
		Tools bool   `json:"tools"`
	}{manager.BearerToken(r.Header.Get("Authorization")), model, tools})
	if err != nil {
		return fail()
	}
	ctx, cancel := context.WithTimeout(r.Context(), maxReservationTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.endpoint, routeContextPath)+maxReservationPath, bytes.NewReader(body))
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
		if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(seconds))
		}
		writeError(w, manager.ErrRateLimited.WithMessage("Tinfoil Max allowance reached. Check usage in Billing."))
		return false
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusBadRequest:
		writeError(w, manager.ErrInvalidRequest.WithStatus(resp.StatusCode).WithMessage("Max access is unavailable for this request."))
		return false
	case http.StatusOK:
		var grant struct {
			Token string `json:"token"`
		}
		if json.NewDecoder(io.LimitReader(resp.Body, routeContextResponseLimit)).Decode(&grant) != nil || grant.Token == "" {
			return fail()
		}
		r.Header.Set("Authorization", "Bearer "+grant.Token)
		return true
	default:
		return fail()
	}
}
