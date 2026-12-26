package manager

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/tinfoilsh/confidential-model-router/autoroute"
)

const (
	modelMetadataHTTPTimeout = 10 * time.Second

	// maxIntelligenceScore is the upper bound of the Artificial Analysis
	// Intelligence Index, which the control plane publishes per model and
	// reasoning setting.
	maxIntelligenceScore = 100
)

type ModelPricing struct {
	InputTokenPricePer1M       float64  `json:"inputTokenPricePer1M"`
	OutputTokenPricePer1M      float64  `json:"outputTokenPricePer1M"`
	CachedInputTokenPricePer1M *float64 `json:"cachedInputTokenPricePer1M,omitempty"`
	RequestPrice               float64  `json:"requestPrice"`
}

// ModelIntelligence describes how capable a chat model is under each
// reasoning setting a client can select (off, on, low, medium, high), and how
// to apply that setting to a request.
type ModelIntelligence struct {
	Scores    map[string]int
	Reasoning *autoroute.Reasoning
}

type openAIModelEntry struct {
	ID              string               `json:"id"`
	Multimodal      bool                 `json:"multimodal"`
	Type            string               `json:"type"`
	Pricing         *ModelPricing        `json:"pricing"`
	Intelligence    map[string]int       `json:"intelligence"`
	ReasoningParams *autoroute.Reasoning `json:"reasoning_params"`
	Aliases         []string             `json:"aliases"`
}

type openAIModelsList struct {
	Data []openAIModelEntry `json:"data"`
}

// IsMultimodal reports whether the named model accepts image content parts.
func (em *EnclaveManager) IsMultimodal(modelName string) bool {
	_, ok := em.multimodalModels.Load(modelName)
	return ok
}

// ModelPricing returns the latest published prices for a model.
func (em *EnclaveManager) ModelPricing(modelName string) (ModelPricing, bool) {
	pricing := em.modelPricing.Load()
	if pricing == nil {
		return ModelPricing{}, false
	}
	value, ok := (*pricing)[modelName]
	return value, ok
}

func (p ModelPricing) valid() bool {
	if p.InputTokenPricePer1M < 0 || p.OutputTokenPricePer1M < 0 || p.RequestPrice < 0 {
		return false
	}
	return p.CachedInputTokenPricePer1M == nil || *p.CachedInputTokenPricePer1M >= 0
}

// ModelIntelligence returns the per-effort intelligence scores and reasoning
// parameters for a chat model, if the control plane publishes them.
func (em *EnclaveManager) ModelIntelligence(modelName string) (ModelIntelligence, bool) {
	intelligence := em.modelIntelligence.Load()
	if intelligence == nil {
		return ModelIntelligence{}, false
	}
	value, ok := (*intelligence)[modelName]
	return value, ok
}

// AutoRouteCatalog returns every chat model with published intelligence
// scores in the shape the auto router ranks over, sorted by name so callers
// see a stable order.
func (em *EnclaveManager) AutoRouteCatalog() []autoroute.Model {
	intelligence := em.modelIntelligence.Load()
	if intelligence == nil {
		return nil
	}
	catalog := make([]autoroute.Model, 0, len(*intelligence))
	for name, entry := range *intelligence {
		catalog = append(catalog, autoroute.Model{
			Name:       name,
			Multimodal: em.IsMultimodal(name),
			Scores:     entry.Scores,
			Reasoning:  entry.Reasoning,
		})
	}
	sort.Slice(catalog, func(i, j int) bool { return catalog[i].Name < catalog[j].Name })
	return catalog
}

// AutoRouteStatus reports whether the caller has a configured pool and whether
// any enclave in that pool has a closed circuit breaker.
func (em *EnclaveManager) AutoRouteStatus(modelName string, caller Caller) (eligible, healthy bool) {
	model, found := em.GetModel(modelName)
	if !found {
		return false, false
	}
	primary, spill, _ := model.ReservationPools(caller)
	if primary != nil && len(primary) == 0 && len(spill) == 0 {
		return false, false
	}
	return true, model.HasHealthyEnclave(primary, spill)
}

// validIntelligence reports whether every published score is inside the
// Artificial Analysis Intelligence Index range.
func validIntelligence(scores map[string]int) bool {
	if len(scores) == 0 {
		return false
	}
	for _, score := range scores {
		if score < 0 || score > maxIntelligenceScore {
			return false
		}
	}
	return true
}

// refreshModelMetadata updates the model pricing and sticky multimodal cache
// in the background. Best-effort: failures leave both caches as-is.
func (em *EnclaveManager) refreshModelMetadata() {
	if em.controlPlaneURL == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), modelMetadataHTTPTimeout)
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, em.controlPlaneURL+"/v1/models", nil)
		if err != nil {
			log.Debugf("multimodal refresh: build request: %v", err)
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			log.Debugf("multimodal refresh: %v", err)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			log.Debugf("multimodal refresh: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
			return
		}

		var parsed openAIModelsList
		if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
			log.Debugf("multimodal refresh: decode: %v", err)
			return
		}

		pricing, intelligence, multimodal := indexModelMetadata(parsed.Data)
		for _, name := range multimodal {
			em.multimodalModels.Store(name, struct{}{})
		}
		em.modelPricing.Store(&pricing)
		em.modelIntelligence.Store(&intelligence)
	}()
}

// indexModelMetadata keys pricing and multimodal support by each model's name
// and aliases, and auto-route scores by its name only, so that auto never
// picks an alias.
func indexModelMetadata(entries []openAIModelEntry) (map[string]ModelPricing, map[string]ModelIntelligence, []string) {
	pricing := make(map[string]ModelPricing, len(entries))
	intelligence := make(map[string]ModelIntelligence, len(entries))
	var multimodal []string
	for _, e := range entries {
		if e.ID == "" {
			continue
		}
		names := append([]string{e.ID}, e.Aliases...)
		if e.Pricing != nil && e.Pricing.valid() {
			for _, name := range names {
				pricing[name] = *e.Pricing
			}
		}
		// Restrict to chat-shaped models so non-chat services that carry
		// multimodal:true don't route PDFs as page images.
		if e.Type != "" && e.Type != "chat" {
			continue
		}
		if validIntelligence(e.Intelligence) {
			intelligence[e.ID] = ModelIntelligence{Scores: e.Intelligence, Reasoning: e.ReasoningParams}
		}
		if e.Multimodal {
			multimodal = append(multimodal, names...)
		}
	}
	return pricing, intelligence, multimodal
}
