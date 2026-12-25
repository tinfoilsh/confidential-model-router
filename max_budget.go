package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tinfoilsh/confidential-model-router/manager"
	usagereporting "github.com/tinfoilsh/usage-reporting-go"
)

const (
	maxAdmissionPath     = "/api/internal/usage-reports/max/admit"
	maxAdmissionTimeout  = 5 * time.Second
	resetTimestampLayout = "2006-01-02 15:04 UTC"
	resetRelativeMax     = 24 * time.Hour
	hoursPerDay          = 24
	minutesPerHour       = 60
	defaultPlanLabel     = "Tinfoil subscription"
)

type maxAllowanceDenial struct {
	Limit    string    `json:"limit"`
	ResetsAt time.Time `json:"resets_at"`
	PlanName string    `json:"plan_name"`
}

func formatResetDuration(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	if d < time.Minute {
		seconds := int((d + time.Second - 1) / time.Second)
		return fmt.Sprintf("%ds", seconds)
	}
	totalMinutes := int((d + time.Minute - 1) / time.Minute)
	days := totalMinutes / (hoursPerDay * minutesPerHour)
	hours := (totalMinutes % (hoursPerDay * minutesPerHour)) / minutesPerHour
	minutes := totalMinutes % minutesPerHour
	switch {
	case days > 0 && hours > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case days > 0:
		return fmt.Sprintf("%dd", days)
	case hours > 0 && minutes > 0:
		return fmt.Sprintf("%dh %dm", hours, minutes)
	case hours > 0:
		return fmt.Sprintf("%dh", hours)
	default:
		return fmt.Sprintf("%dm", minutes)
	}
}

func formatMaxAllowanceMessage(denial maxAllowanceDenial, retrySeconds int, now time.Time) string {
	plan := strings.TrimSpace(denial.PlanName)
	if plan == "" {
		plan = defaultPlanLabel
	}
	window := "allowance"
	switch denial.Limit {
	case "session":
		window = "session allowance"
	case "day":
		window = "daily allowance"
	case "month":
		window = "monthly allowance"
	}
	var resetClause string
	if !denial.ResetsAt.IsZero() {
		remaining := denial.ResetsAt.Sub(now)
		ts := denial.ResetsAt.UTC().Format(resetTimestampLayout)
		switch {
		case remaining <= 0:
			resetClause = " Resets shortly."
		case remaining < resetRelativeMax:
			resetClause = fmt.Sprintf(" Resets in %s (%s).", formatResetDuration(remaining), ts)
		default:
			resetClause = fmt.Sprintf(" Resets on %s.", ts)
		}
	} else if retrySeconds > 0 {
		resetClause = fmt.Sprintf(" Resets in %s.", formatResetDuration(time.Duration(retrySeconds)*time.Second))
	}
	return fmt.Sprintf("%s %s reached.%s Check usage in Billing.", plan, window, resetClause)
}

// A Max bearer is not a model credential. The control plane replaces it with
// one while the subscriber is under every usage limit, so the answer is never
// cached or reused.
func (c *routeContextClient) admitMax(ctx context.Context, headers http.Header) *routeContextError {
	fail := func() *routeContextError {
		return &routeContextError{apiError: manager.ErrServer.WithStatus(http.StatusServiceUnavailable).WithMessage("Could not check subscription usage. Please retry.")}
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
		var info maxAllowanceDenial
		_ = json.NewDecoder(io.LimitReader(resp.Body, routeContextResponseLimit)).Decode(&info)
		retrySeconds := 0
		if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds > 0 {
			retrySeconds = seconds
		}
		denial := &routeContextError{apiError: manager.ErrRateLimited.WithMessage("%s", formatMaxAllowanceMessage(info, retrySeconds, time.Now().UTC()))}
		if retrySeconds > 0 {
			denial.retryAfter = strconv.Itoa(retrySeconds)
		}
		return denial
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusBadRequest:
		return &routeContextError{apiError: manager.ErrInvalidRequest.WithStatus(resp.StatusCode).WithMessage("Subscription access is unavailable for this request.")}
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
