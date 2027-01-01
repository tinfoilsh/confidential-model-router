package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/tinfoilsh/confidential-model-router/manager"
	"github.com/tinfoilsh/confidential-model-router/subscription"
)

const (
	resetTimestampLayout = "2006-01-02 15:04 UTC"
	resetRelativeMax     = 24 * time.Hour
	hoursPerDay          = 24
	minutesPerHour       = 60
	defaultPlanLabel     = "Tinfoil subscription"
)

type planAllowanceDenial struct {
	Limit    string    `json:"limit"`
	ResetsAt time.Time `json:"resets_at"`
	PlanName string    `json:"plan_name"`
	Message  string    `json:"message"`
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

func formatPlanAllowanceMessage(denial planAllowanceDenial, retrySeconds int, now time.Time) string {
	if denial.Message != "" {
		return denial.Message
	}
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

func parseSubscriptionDenial(status int, body io.Reader) (*manager.APIError, bool) {
	var envelope manager.ErrorEnvelope
	if json.NewDecoder(body).Decode(&envelope) != nil || envelope.Error.Message == "" || envelope.Error.Type == "" {
		return nil, false
	}
	var code, param string
	if envelope.Error.Code != nil {
		code = *envelope.Error.Code
	}
	if envelope.Error.Param != nil {
		param = *envelope.Error.Param
	}
	return &manager.APIError{
		Status:  status,
		Type:    envelope.Error.Type,
		Code:    code,
		Param:   param,
		Message: envelope.Error.Message,
	}, true
}

// A Max bearer is not a model credential. The control plane replaces it with
// one while the subscriber is under every usage limit, so the answer is never
// cached or reused.
func (c *routeContextClient) admitAgent(ctx context.Context, headers http.Header) (context.Context, func(), *routeContextError) {
	return c.exchangeAgentToken(ctx, headers, false)
}

func (c *routeContextClient) admitAgentTokenize(ctx context.Context, headers http.Header) (context.Context, func(), *routeContextError) {
	return c.exchangeAgentToken(ctx, headers, true)
}

func (c *routeContextClient) exchangeAgentToken(ctx context.Context, headers http.Header, tokenize bool) (context.Context, func(), *routeContextError) {
	fail := func() *routeContextError {
		return &routeContextError{apiError: manager.ErrServer.WithStatus(http.StatusServiceUnavailable).WithMessage("Could not check subscription usage. Please retry.")}
	}
	if c == nil || c.httpClient == nil || *usageReporterSecret == "" {
		return ctx, nil, fail()
	}
	client := subscription.Client{
		BaseURL: strings.TrimSuffix(c.endpoint, routeContextPath), Transport: c.httpClient.Transport,
		ReporterID: *usageReporterID, Secret: *usageReporterSecret,
	}
	bearer := manager.BearerToken(headers.Get("Authorization"))
	var (
		resp *http.Response
		err  error
	)
	if tokenize {
		resp, err = client.AdmitTokenize(ctx, bearer)
	} else {
		resp, err = client.Admit(ctx, bearer)
	}
	if err != nil {
		return ctx, nil, fail()
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		var info planAllowanceDenial
		_ = json.NewDecoder(io.LimitReader(resp.Body, routeContextResponseLimit)).Decode(&info)
		retrySeconds := 0
		if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds > 0 {
			retrySeconds = seconds
		}
		denial := &routeContextError{apiError: manager.ErrRateLimited.WithMessage("%s", formatPlanAllowanceMessage(info, retrySeconds, time.Now().UTC()))}
		if retrySeconds > 0 {
			denial.retryAfter = strconv.Itoa(retrySeconds)
		}
		return ctx, nil, denial
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusBadRequest:
		apiErr, ok := parseSubscriptionDenial(resp.StatusCode, io.LimitReader(resp.Body, routeContextResponseLimit))
		if !ok {
			return ctx, nil, fail()
		}
		return ctx, nil, &routeContextError{apiError: apiErr}
	case http.StatusOK:
		var grant subscription.Grant
		if json.NewDecoder(io.LimitReader(resp.Body, routeContextResponseLimit)).Decode(&grant) != nil || grant.Token == "" {
			return ctx, nil, fail()
		}
		headers.Set("Authorization", "Bearer "+grant.Token)
		held, finish := client.Hold(ctx, grant.LeaseID, func(err error) {
			log.WithError(err).Warn("could not update subscription request lease")
		})
		return held, finish, nil
	default:
		return ctx, nil, fail()
	}
}
