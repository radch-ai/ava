package providers

// verifySave: the one immediate block, the model choice, and the probe.

import (
	"net/http"
	"strings"
	"testing"

	"github.com/radch-ai/ava/backend/apitypes"
)

func TestVerifySaveListingRejectionBlocksBeforePrompt(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		base, requests := probeServer(t, probeServerOpts{key: "k-1", listingStatus: status})

		err := verifySave(t.Context(), base+"/v1", "k-1", apitypes.ProviderProtocolOpenAIResponses, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "key missing or invalid") {
			t.Errorf("listing %d: verifySave = %v, want key-missing-or-invalid failure", status, err)
		}
		if sent := posts(*requests); len(sent) != 0 {
			t.Errorf("listing %d: probe POSTs = %v, want none (blocked before any prompt)", status, sent)
		}
	}
}

func TestVerifySaveProbesWithFirstLiveModel(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{key: "k-1", listing: `{"data":[{"id":"z"},{"id":"a"}]}`})

	if err := verifySave(t.Context(), base+"/v1", "k-1", apitypes.ProviderProtocolOpenAIResponses, nil, nil); err != nil {
		t.Fatalf("verifySave: %v", err)
	}
	sent := posts(*requests)
	if len(sent) != 1 || !strings.Contains(sent[0], "POST /v1/responses model=a ") {
		t.Fatalf("probe POSTs = %v, want one with the first live model a", sent)
	}
}

func TestVerifySaveProbesWithCatalogModelOn404(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{listingStatus: http.StatusNotFound})

	if err := verifySave(t.Context(), base+"/v1", "", apitypes.ProviderProtocolOpenAIResponses,
		catalogStore(t, map[string][]string{base + "/v1": {"c2", "c1"}}), nil); err != nil {
		t.Fatalf("verifySave: %v", err)
	}
	sent := posts(*requests)
	if len(sent) != 1 || !strings.Contains(sent[0], "model=c1 ") {
		t.Fatalf("probe POSTs = %v, want one with the first catalog model c1", sent)
	}
}

func TestVerifySaveProbesWithFirstCustomWhenNoSystemModels(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{listingStatus: http.StatusNotFound})
	custom := []apitypes.ProviderModel{{ID: "u2"}, {ID: "u1"}}

	if err := verifySave(t.Context(), base+"/v1", "", apitypes.ProviderProtocolOpenAIResponses, nil, custom); err != nil {
		t.Fatalf("verifySave: %v", err)
	}
	sent := posts(*requests)
	if len(sent) != 1 || !strings.Contains(sent[0], "model=u2 ") {
		t.Fatalf("probe POSTs = %v, want one with the first custom model u2 (stored order)", sent)
	}
}

func TestVerifySaveNoModelMeansNoProbe(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{
		listingStatus: http.StatusNotFound,
		probe:         func(string) int { return http.StatusInternalServerError },
	})

	if err := verifySave(t.Context(), base+"/v1", "", apitypes.ProviderProtocolOpenAIResponses, nil, nil); err != nil {
		t.Fatalf("verifySave with no model = %v, want nil (saves as is)", err)
	}
	if sent := posts(*requests); len(sent) != 0 {
		t.Errorf("probe POSTs = %v, want none when no model is known", sent)
	}
}

func TestVerifySaveErrorBodyListingIsNotABlock(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{
		listing: `{"code":1001,"msg":"bad key","success":false}`,
	})

	custom := []apitypes.ProviderModel{{ID: "u1"}}
	if err := verifySave(t.Context(), base+"/v1", "", apitypes.ProviderProtocolOpenAIResponses, nil, custom); err != nil {
		t.Fatalf("verifySave with a 2xx error-body listing = %v, want nil", err)
	}
	sent := posts(*requests)
	if len(sent) != 1 || !strings.Contains(sent[0], "model=u1 ") {
		t.Fatalf("probe POSTs = %v, want one with the custom model u1", sent)
	}
}

func TestVerifySaveUnreachableBlocks(t *testing.T) {
	err := verifySave(t.Context(), "http://127.0.0.1:1/v1", "k-1", apitypes.ProviderProtocolOpenAIResponses, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "could not reach") {
		t.Fatalf("unreachable verifySave = %v, want could-not-reach failure", err)
	}
}

func TestVerifySaveProbeFailureCarriesModel(t *testing.T) {
	base, _ := probeServer(t, probeServerOpts{
		listing: `{"data":[{"id":"a"}]}`,
		probe:   func(string) int { return http.StatusNotFound },
	})

	err := verifySave(t.Context(), base+"/v1", "", apitypes.ProviderProtocolOpenAIResponses, nil, nil)
	if err == nil {
		t.Fatal("verifySave with a rejected probe = nil, want failure")
	}
	for _, want := range []string{`model "a"`, "HTTP 404", "probe rejected"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to name %q", err, want)
		}
	}
}

// resolveModels returns the live error with the fallback's answer, so
// the save path decides the block rule from one listing read.
func TestResolveModelsReturnsTheLiveError(t *testing.T) {
	base, _ := probeServer(t, probeServerOpts{key: "k-1", listingStatus: http.StatusUnauthorized})
	models, source, err := resolveModels(t.Context(), base+"/v1", "k-1", apitypes.ProviderProtocolOpenAIResponses, nil)
	if listingStatus(err) != http.StatusUnauthorized {
		t.Fatalf("listingStatus(err) = %d, want 401 (err %v)", listingStatus(err), err)
	}
	if source != apitypes.ModelSourceNone || len(models) != 0 {
		t.Errorf("401 listing: models=%v source=%q, want no models and source none", models, source)
	}

	base, _ = probeServer(t, probeServerOpts{listingStatus: http.StatusNotFound})
	models, source, err = resolveModels(t.Context(), base+"/v1", "", apitypes.ProviderProtocolOpenAIResponses,
		catalogStore(t, map[string][]string{base + "/v1": {"c1"}}))
	if listingStatus(err) != http.StatusNotFound {
		t.Fatalf("listingStatus(err) = %d, want 404 (err %v)", listingStatus(err), err)
	}
	if source != apitypes.ModelSourceCatalog || len(models) != 1 || models[0].ID != "c1" {
		t.Errorf("404 listing with catalog: models=%v source=%q, want [c1] from catalog", models, source)
	}
}

// One save reads the listing once: a second save inside the cache
// window reads it from the cache.
func TestVerifySaveMakesOneListingRequest(t *testing.T) {
	base, requests := probeServer(t, probeServerOpts{key: "k-1", listing: `{"data":[{"id":"m1"}]}`})
	for range 2 {
		if err := verifySave(t.Context(), base+"/v1", "k-1", apitypes.ProviderProtocolOpenAIResponses, nil, nil); err != nil {
			t.Fatalf("verifySave: %v", err)
		}
	}
	var gets, sent int
	for _, line := range *requests {
		if strings.HasPrefix(line, "GET ") {
			gets++
		}
		if strings.HasPrefix(line, "POST ") {
			sent++
		}
	}
	if gets != 1 || sent != 2 {
		t.Fatalf("recorded = %v, want one listing GET and two probe POSTs", *requests)
	}
}
