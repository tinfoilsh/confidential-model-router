//go:build localharness

package manager

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"time"
)

// fakeEnclaveClient reaches a test server that no attestation covers.
type fakeEnclaveClient struct {
	http.RoundTripper
}

func (fakeEnclaveClient) current() attestation { return attestation{} }

func (fakeEnclaveClient) reverify(context.Context) (attestation, error) {
	return attestation{}, nil
}

// InstallFakeEnclaveForTest registers ts as the only enclave for modelName,
// trusting only the test server's certificate. It exists so the real request path can be exercised
// against a local upstream when attested enclaves are unreachable, and is
// compiled only under the localharness build tag.
func InstallFakeEnclaveForTest(em *EnclaveManager, modelName string, ts *httptest.Server) error {
	model, ok := em.GetModel(modelName)
	if !ok {
		return fmt.Errorf("model %s not configured", modelName)
	}
	host := strings.TrimPrefix(ts.URL, "https://")
	client := fakeEnclaveClient{ts.Client().Transport}
	cb := newCircuitBreaker()
	model.mu.Lock()
	for existing, e := range model.Enclaves {
		e.shutdown()
		delete(model.Enclaves, existing)
	}
	model.installEnclaveLocked(host, &Enclave{
		host:      host,
		modelName: modelName,
		client:    client,
		proxy:     newProxy(host, modelName, client, em.billingCollector, cb),
		metrics:   newEnclaveMetrics(host, modelName),
		cb:        cb,
		pricing:   em.ModelPricing,
	})
	model.mu.Unlock()
	em.stateMu.Lock()
	em.lastSuccessfulUpdate = time.Now()
	em.stateMu.Unlock()
	return nil
}

// PollPromptWorkForTest samples the metrics page of every enclave installed
// for modelName once, through the enclave's own client, in place of the
// poller that no test enclave runs.
func PollPromptWorkForTest(ctx context.Context, em *EnclaveManager, modelName string) error {
	model, ok := em.GetModel(modelName)
	if !ok {
		return fmt.Errorf("model %s not configured", modelName)
	}
	model.mu.RLock()
	places := model.placesByWorkLocked()
	enclaves := slices.Collect(maps.Values(model.Enclaves))
	model.mu.RUnlock()
	for _, enclave := range enclaves {
		enclave.metrics.client.Transport = enclave.client
		enclave.metrics.watchPromptWork(places)
		enclave.metrics.scrape(ctx)
	}
	return nil
}

// ForwardedPromptWorkForTest returns, for each enclave of modelName, the
// prompt tokens of the requests that the router counts beside the figure of
// the enclave's engine. It returns nil for a model that is not configured.
func ForwardedPromptWorkForTest(em *EnclaveManager, modelName string) map[string]float64 {
	model, ok := em.GetModel(modelName)
	if !ok {
		return nil
	}
	model.mu.RLock()
	defer model.mu.RUnlock()
	forwarded := make(map[string]float64, len(model.Enclaves))
	for host, enclave := range model.Enclaves {
		forwarded[host] = enclave.metrics.prompts.forwarded()
	}
	return forwarded
}
