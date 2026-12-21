package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
	"gopkg.in/yaml.v2"
)

// CacheRouteConfig is the per-model cache-aware routing knob. Mode is the
// rollout control: "off" (default), "shadow" (compute and meter the would-be
// routing decision without acting), or "enforced" (route keyed requests to
// their cache-aware pick). The remaining fields tune the measurement; zero
// means "use the cacheroute package default".
type CacheRouteConfig struct {
	Mode                   string  `yaml:"mode"`
	RetentionWindowMinutes int     `yaml:"retention_window_minutes,omitempty"`
	MinPromptBytes         int     `yaml:"min_prompt_bytes,omitempty"`
	SplitThresholdRPM      float64 `yaml:"split_threshold_rpm,omitempty"`
	// MaxInflightDelta caps how much deeper in-flight a warm pick may be
	// than the pool's least-loaded replica before the pick falls back to
	// least-loaded routing. 0 is the strictest cap (warm only on a tie);
	// negative disables the cap, and so does omitted unless the model keys
	// by conversation (see InflightDelta). A pointer so 0 and omitted stay
	// distinguishable.
	MaxInflightDelta *int `yaml:"max_inflight_delta,omitempty"`
	// StayAfterMove keeps a key on the replica the load cap moved it to,
	// for as long as that replica stays within the cap and the key keeps
	// arriving, instead of sending it back to its home. Each router
	// instance remembers its own moves only.
	StayAfterMove bool `yaml:"stay_after_move,omitempty"`
	// KeyByConversation derives two keys instead of one: tools and system
	// prompt choose a set of replicas, and prompt_cache_key or the first
	// user message chooses the replica inside the set. Omitted means true;
	// false keeps the one key. A pointer so false and omitted stay
	// distinguishable. Changing it re-homes every key of the model. See
	// docs/routing.md.
	KeyByConversation *bool `yaml:"key_by_conversation,omitempty"`
	// MaxPendingPromptTokens caps a replica by the prompt tokens it has
	// still to compute instead of by its in-flight requests, for a model
	// that keys by conversation: it is the most a replica may have pending
	// and take a first turn; a later turn keeps the in-flight cap alone.
	// Omitted or zero keeps the in-flight cap alone. See docs/routing.md.
	MaxPendingPromptTokens int `yaml:"max_pending_prompt_tokens,omitempty"`
	// SpeedWeights gives each replica a share of the model's keys in
	// proportion to the prefill speed its engines report, so a pool of
	// unequal GPUs sends more keys to the faster ones: "shadow" meters what
	// the weights would move, "enforced" places by them, omitted or "off"
	// keeps equal shares. Enforcing or leaving it re-homes the keys the
	// weights move. See docs/routing.md.
	SpeedWeights string `yaml:"speed_weights,omitempty"`
}

// KeysByConversation reports whether the model derives a set key and a
// conversation key, which it does unless key_by_conversation is false.
func (c *CacheRouteConfig) KeysByConversation() bool {
	return c != nil && (c.KeyByConversation == nil || *c.KeyByConversation)
}

// conversationInflightDelta is the load cap of a model that keys by
// conversation and names none: without a cap, one busy conversation would
// keep all its requests on one replica.
const conversationInflightDelta = 2

// InflightDelta returns the model's load cap on warm picks, negative when it
// has none.
func (c *CacheRouteConfig) InflightDelta() int {
	switch {
	case c == nil:
		return -1
	case c.MaxInflightDelta != nil:
		return max(*c.MaxInflightDelta, -1)
	case c.KeysByConversation():
		return conversationInflightDelta
	}
	return -1
}

// ReservationConfig dedicates a subset of a model's enclaves to the listed
// orgs or users: only their traffic may use those enclaves. Shared capacity can serve
// spillover according to the caller's routing policy.
type ReservationConfig struct {
	OrgIDs   []string `yaml:"org_ids" json:"org_ids"`
	UserIDs  []string `yaml:"user_ids,omitempty" json:"user_ids,omitempty"`
	Enclaves []string `yaml:"enclaves" json:"enclaves"`
	// A nil block inherits the model policy; a present block replaces it.
	Overload *OverloadConfig `yaml:"overload,omitempty" json:"overload,omitempty"`
}

// Model represents the configuration for a single model. Admission policy is
// owned by the control plane; a `rate_limit` key in runtime YAML is ignored
// like any other unknown key.
type Model struct {
	// Repo is a GitHub repository and Project a config registry project,
	// written org/project. They are separate trust anchors: an enclave
	// launched from either one is accepted.
	Repo         string              `yaml:"repo"`
	Project      string              `yaml:"project,omitempty"`
	Hostnames    []string            `yaml:"enclaves"`
	Overload     *OverloadConfig     `yaml:"overload,omitempty"`
	CacheRoute   *CacheRouteConfig   `yaml:"cache_route,omitempty"`
	Reservations []ReservationConfig `yaml:"reservations,omitempty"`
}

// OverloadConfig describes optional overload thresholds for a model.
//
// MaxRequestsWaiting is the trip mark: a backend whose queue depth reaches it
// is flagged overloaded. ClearRequestsWaiting is the hysteresis clear mark:
// the flag clears only once the queue drains back down to it, so a backend
// hovering around the trip mark doesn't flap in and out of overload on every
// poll. Zero deliberately means omitted (the default of half the trip mark
// applies); a trip mark of 1 therefore clears only when the queue is empty.
// Queue depths are integral, so setting the clear
// mark to MaxRequestsWaiting-1 disables hysteresis.
type OverloadConfig struct {
	MaxRequestsWaiting   int `yaml:"max_requests_waiting"`
	ClearRequestsWaiting int `yaml:"clear_requests_waiting,omitempty"`
	// Running load sets a soft tier preference; only the waiting limit
	// rejects ordinary traffic. Zero disables the running threshold.
	// Samples are not atomic admission caps. See docs/routing.md.
	SoftMaxRequestsRunning int `yaml:"soft_max_requests_running,omitempty"`
	RetryAfterMinutes      int `yaml:"retry_after_minutes"`
}

func (c *OverloadConfig) Enabled() bool {
	return c != nil && (c.MaxRequestsWaiting > 0 || c.SoftMaxRequestsRunning > 0)
}

// Marks returns the overload trip and clear thresholds. When
// ClearRequestsWaiting is zero (omitted) or out of range (it must sit below
// the trip mark), the clear mark defaults to half the trip mark. Only
// meaningful when MaxRequestsWaiting is positive.
func (c *OverloadConfig) Marks() (trip, clear int) {
	trip = c.MaxRequestsWaiting
	clear = c.ClearRequestsWaiting
	if clear <= 0 || clear >= trip {
		clear = trip / 2
	}
	return trip, clear
}

const defaultRetryAfterMinutes = 1

func (c *OverloadConfig) normalized() OverloadConfig {
	var resolved OverloadConfig
	if c == nil {
		return resolved
	}
	resolved.SoftMaxRequestsRunning = max(c.SoftMaxRequestsRunning, 0)
	if c.MaxRequestsWaiting > 0 {
		resolved.MaxRequestsWaiting, resolved.ClearRequestsWaiting = c.Marks()
		resolved.RetryAfterMinutes = c.RetryAfterMinutes
		if resolved.RetryAfterMinutes <= 0 {
			resolved.RetryAfterMinutes = defaultRetryAfterMinutes
		}
	}
	return resolved
}

func (c *OverloadConfig) RetryAfter() time.Duration {
	return time.Duration(c.normalized().RetryAfterMinutes) * time.Minute
}

// Config represents the configuration structure matching config.yml
type Config struct {
	Models map[string]Model `yaml:"models"`
}

// FromBytes parses a YAML config from bytes
func FromBytes(data []byte) (*Config, error) {
	var config Config
	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("failed to parse runtime config: %w", err)
	}
	for name, model := range config.Models {
		hosts := make(map[string]bool, len(model.Hostnames))
		for _, host := range model.Hostnames {
			hosts[host] = true
		}
		byOrg := make(map[string]OverloadConfig)
		byUser := make(map[string]OverloadConfig)
		reservedBy := make(map[string]int)
		for i, reservation := range model.Reservations {
			if len(reservation.OrgIDs) == 0 && len(reservation.UserIDs) == 0 {
				return nil, fmt.Errorf("model %q: reservation #%d: org_ids or user_ids is required", name, i+1)
			}
			if len(reservation.Enclaves) == 0 {
				return nil, fmt.Errorf("model %q: reservation #%d lists no enclaves", name, i+1)
			}
			policy := model.Overload
			if reservation.Overload != nil {
				policy = reservation.Overload
			}
			resolved := policy.normalized()
			for _, org := range reservation.OrgIDs {
				if strings.TrimSpace(org) == "" || strings.TrimSpace(org) != org {
					return nil, fmt.Errorf("model %q: reservation #%d: org_ids contains an invalid org id (%q)", name, i+1, org)
				}
				if previous, ok := byOrg[org]; ok && previous != resolved {
					return nil, fmt.Errorf("model %s: reservations for the same organization must use the same tier policy", name)
				}
				byOrg[org] = resolved
			}
			for _, user := range reservation.UserIDs {
				if strings.TrimSpace(user) == "" || strings.TrimSpace(user) != user {
					return nil, fmt.Errorf("model %q: reservation #%d: user_ids contains an invalid user id (%q)", name, i+1, user)
				}
				if previous, ok := byUser[user]; ok && previous != resolved {
					return nil, fmt.Errorf("model %s: reservations for the same user must use the same tier policy", name)
				}
				byUser[user] = resolved
			}
			for _, host := range reservation.Enclaves {
				if !hosts[host] {
					return nil, fmt.Errorf("model %q: reservation #%d references enclave %q, which is not in the model's enclave list", name, i+1, host)
				}
				if previous, exists := reservedBy[host]; exists {
					return nil, fmt.Errorf("model %q: enclave %q is reserved by both reservation #%d and #%d", name, host, previous, i+1)
				}
				reservedBy[host] = i + 1
			}
		}
	}

	return &config, nil
}

// Loads configuration from a URL or file
func Load(url string, sha256_required bool) (*Config, error) {
	return LoadContext(context.Background(), url, sha256_required)
}

func LoadContext(ctx context.Context, url string, sha256_required bool) (*Config, error) {
	cleanURL, expectedSHA := parseURLWithSHA(url)
	log.Debugf("loading config from %s (sha256_required=%v)", cleanURL, sha256_required)
	if sha256_required {
		if expectedSHA == "" {
			return nil, fmt.Errorf("sha256 required for %s", url)
		}
	}
	var data []byte
	var err error
	if !strings.HasPrefix(cleanURL, "https") {
		if strings.HasPrefix(cleanURL, "http") {
			return nil, fmt.Errorf("http is not supported for config URLs. Use https instead.")
		}
		data, err = os.ReadFile(cleanURL)
		if err != nil {
			return nil, fmt.Errorf("failed to read runtime config: %w", err)
		}
	} else {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cleanURL, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to create runtime config request: %w", err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch runtime config: %w", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("failed to fetch runtime config: HTTP %d", resp.StatusCode)
		}

		data, err = io.ReadAll(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("failed to read runtime config: %w", err)
		}
	}

	// Optional integrity verification via URL fragment: #sha256=<hex>
	if expectedSHA != "" {
		sum := sha256.Sum256(data)
		actual := hex.EncodeToString(sum[:])
		if !strings.EqualFold(actual, expectedSHA) {
			return nil, fmt.Errorf("runtime config sha256 mismatch: expected %s, got %s", expectedSHA, actual)
		}
		log.Debug("config sha256 verification passed")
	}

	return FromBytes(data)
}

// ValidateTrustAnchors reports a model that names neither a repository nor a
// registry project, which leaves nothing to verify its enclaves against. It
// is for the config the router starts from: a runtime config supplies no
// trust anchors and is not held to it.
func (c *Config) ValidateTrustAnchors() error {
	for name, model := range c.Models {
		if model.Repo == "" && model.Project == "" {
			return fmt.Errorf("model %q: repo or project is required", name)
		}
	}
	return nil
}

// parseURLWithSHA extracts an optional sha256 hash provided via fragment:
//
//	"<url-or-path>@sha256:<hex>"
//
// Returns the URL/path without the fragment and the expected hex string (or empty).
func parseURLWithSHA(input string) (string, string) {
	parts := strings.SplitN(input, "@", 2)
	if len(parts) == 1 {
		return input, ""
	}
	fragment := parts[1]
	const prefix = "sha256:"
	if strings.HasPrefix(strings.ToLower(fragment), prefix) {
		return parts[0], fragment[len(prefix):]
	}
	// Unknown fragment: ignore for loading purposes
	return parts[0], ""
}
