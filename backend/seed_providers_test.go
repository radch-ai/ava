package backend

// The seeder is exercised against a real New handler and an inline listing
// server; newBackend seeds explicitly the way cmd/ava does at boot:
//
//	go test ./backend -run SeedProviders

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

const seedListing = `{"data":[{"id":"seed-model","max_input_tokens":200000,"max_tokens":64000}],"has_more":false}`

// seedEnv points all four AVA_DEV_* variables at one inline server that
// answers both protocols' listing routes — GET {base}/models for OpenAI,
// GET {base}/v1/models for Anthropic — with listing, and 401 once reject
// is set, and answers the prompt probe (POST …/responses, POST
// …/v1/messages) with 200, or 401 once probeReject is set. A base URL per
// protocol and the given keys are bound; the seeder requires all four,
// so every seed here sets both protocols, with keylessAPIKey standing for
// "no key". hits counts listing fetches, so a test can prove a probe
// reached the endpoint. This stands in for a real provider; no fake
// provider package is involved.
func seedEnv(t *testing.T, listing, openaiKey, anthropicKey string) (hits *atomic.Int32, reject, probeReject *atomic.Bool) {
	t.Helper()
	hits, reject, probeReject = &atomic.Int32{}, &atomic.Bool{}, &atomic.Bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost &&
			(strings.HasSuffix(r.URL.Path, "/responses") || strings.HasSuffix(r.URL.Path, "/v1/messages")) {
			if probeReject.Load() {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"probe rejected"}}`))
				return
			}
			var body struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if strings.HasSuffix(r.URL.Path, "/responses") {
				_, _ = fmt.Fprintf(w, `{"id":"resp_1","object":"response","created_at":0,"model":%q,"status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`, body.Model)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":"msg_1","type":"message","role":"assistant","model":%q,"content":[],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}`, body.Model)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/models") {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		if reject.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`))
			return
		}
		_, _ = w.Write([]byte(listing))
	}))
	t.Cleanup(srv.Close)

	// A per-test base URL keeps the listing cache (keyed by protocol, base
	// URL and key digest) from answering across tests.
	unique := strings.ReplaceAll(t.Name(), "/", "-")
	t.Setenv("AVA_DEV_OPENAI_BASE_URL", fmt.Sprintf("%s/openai-%s", srv.URL, unique))
	t.Setenv("AVA_DEV_OPENAI_API_KEY", openaiKey)
	t.Setenv("AVA_DEV_ANTHROPIC_BASE_URL", fmt.Sprintf("%s/anthropic-%s", srv.URL, unique))
	t.Setenv("AVA_DEV_ANTHROPIC_API_KEY", anthropicKey)
	return hits, reject, probeReject
}

// newBackend opens a backend on a fresh database and seeds it; seedEnv must
// have run first.
func newBackend(t *testing.T) (api http.Handler, sqlDB *sql.DB, err error) {
	t.Helper()
	sqlDB = testdb.Open(t, true)
	api, _, _, err = New(sqlDB, zerolog.Nop(), bytes.Repeat([]byte{0x42}, 32),
		DefaultToolLimits(), "", nil, OAuthConfig{}, "")
	if err != nil {
		return api, sqlDB, err
	}
	err = SeedDevProviders(context.Background(), api, zerolog.Nop())
	return api, sqlDB, err
}

// newSeededBackend opens a backend and fails the test when its boot seed
// fails.
func newSeededBackend(t *testing.T) http.Handler {
	t.Helper()
	api, _, err := newBackend(t)
	if err != nil {
		t.Fatalf("open backend: %v", err)
	}
	return api
}

func listProviders(t *testing.T, api http.Handler) []apitypes.Provider {
	t.Helper()
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/providers", nil))
	var got apitypes.GetProvidersResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("GET /providers: %v (%s)", err, rec.Body.String())
	}
	return got.Providers
}

func providerModels(t *testing.T, api http.Handler, id string) []string {
	t.Helper()
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/providers/"+id+"/models", nil))
	var got apitypes.ProviderModelsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("GET /providers/%s/models: %v (%s)", id, err, rec.Body.String())
	}
	return got.SystemModels
}

// seed runs the seeder again and fails the test on an error.
func seed(t *testing.T, api http.Handler) {
	t.Helper()
	if err := SeedDevProviders(context.Background(), api, zerolog.Nop()); err != nil {
		t.Fatalf("SeedDevProviders: %v", err)
	}
}

// setSeedKeys re-points the two key variables at the seeder's next run.
func setSeedKeys(t *testing.T, openaiKey, anthropicKey string) {
	t.Helper()
	t.Setenv("AVA_DEV_OPENAI_API_KEY", openaiKey)
	t.Setenv("AVA_DEV_ANTHROPIC_API_KEY", anthropicKey)
}

func TestSeedProvidersMissingEnv(t *testing.T) {
	const (
		openaiURL    = "AVA_DEV_OPENAI_BASE_URL"
		openaiKey    = "AVA_DEV_OPENAI_API_KEY"
		anthropicURL = "AVA_DEV_ANTHROPIC_BASE_URL"
		anthropicKey = "AVA_DEV_ANTHROPIC_API_KEY"
	)
	for _, tt := range []struct {
		name    string
		missing []string
		unset   bool
	}{
		{"openai URL", []string{openaiURL}, false},
		{"openai key", []string{openaiKey}, false},
		{"anthropic URL", []string{anthropicURL}, false},
		{"anthropic key", []string{anthropicKey}, false},
		{"both URLs unset", []string{openaiURL, anthropicURL}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(openaiURL, "http://openai.invalid")
			t.Setenv(openaiKey, "openai-test-key")
			t.Setenv(anthropicURL, "http://anthropic.invalid")
			t.Setenv(anthropicKey, "anthropic-test-key")
			for _, name := range tt.missing {
				t.Setenv(name, "")
				if tt.unset {
					if err := os.Unsetenv(name); err != nil {
						t.Fatal(err)
					}
				}
			}

			api := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				t.Fatalf("incomplete dev configuration called %s %s", r.Method, r.URL.Path)
			})
			err := SeedDevProviders(context.Background(), api, zerolog.Nop())
			if err == nil {
				t.Fatal("incomplete dev configuration did not return an error")
			}
			for _, name := range tt.missing {
				if !strings.Contains(err.Error(), name) {
					t.Errorf("error %q does not name %s", err, name)
				}
			}
			for _, key := range []string{"openai-test-key", "anthropic-test-key"} {
				if strings.Contains(err.Error(), key) {
					t.Error("configuration error contains an API key")
				}
			}
		})
	}
}

func TestSeedProvidersKeyedAndKeyless(t *testing.T) {
	hits, _, _ := seedEnv(t, seedListing, "seed-key", keylessAPIKey)
	api := newSeededBackend(t)

	rows := listProviders(t, api)
	if len(rows) != 2 {
		t.Fatalf("providers = %+v, want Dev (OpenAI) and Dev (Anthropic)", rows)
	}
	if row := rows[0]; row.ID == "" || row.Name != "Dev (OpenAI)" || !row.HasKey ||
		row.Protocol != apitypes.ProviderProtocolOpenAIResponses ||
		!slices.Equal(providerModels(t, api, row.ID), []string{"seed-model"}) {
		t.Errorf("row = %+v, want keyed Dev (OpenAI) openai listing seed-model", row)
	}
	if row := rows[1]; row.ID == "" || row.Name != "Dev (Anthropic)" || row.HasKey ||
		row.Protocol != apitypes.ProviderProtocolAnthropic ||
		!slices.Equal(providerModels(t, api, row.ID), []string{"seed-model"}) {
		t.Errorf("row = %+v, want keyless Dev (Anthropic) anthropic listing seed-model", row)
	}
	if hits.Load() == 0 {
		t.Error("the seed never probed the listing")
	}
}

// TestSeedProvidersRejectedProbeLeavesRowsUnchanged proves the patch re-probes;
// a listing count cannot, because the fetch after every upsert misses the
// cache whenever the key changes.
func TestSeedProvidersReseedPatches(t *testing.T) {
	_, reject, _ := seedEnv(t, seedListing, "k1", keylessAPIKey)
	api := newSeededBackend(t)
	rows := listProviders(t, api)
	if len(rows) != 2 {
		t.Fatalf("after boot seed providers = %+v, want two rows", rows)
	}
	firstOpenAI, firstAnthropic := rows[0].ID, rows[1].ID

	// A keyed re-seed replaces the key on the reused rows.
	setSeedKeys(t, "k2", "k2")
	seed(t, api)
	if rows = listProviders(t, api); len(rows) != 2 || rows[0].ID != firstOpenAI || rows[1].ID != firstAnthropic {
		t.Fatalf("after re-seed providers = %+v, want the reused rows %s, %s", rows, firstOpenAI, firstAnthropic)
	}
	if rows[0].HasKey != true || rows[1].HasKey != true {
		t.Fatalf("after keyed re-seed providers = %+v, want two keyed rows", rows)
	}

	// A keyless re-seed sends an empty apiKey, as the API's own keyless
	// patch does: the stored keys are gone.
	setSeedKeys(t, keylessAPIKey, keylessAPIKey)
	seed(t, api)
	if rows = listProviders(t, api); len(rows) != 2 || rows[0].HasKey || rows[1].HasKey {
		t.Fatalf("after keyless re-seed providers = %+v, want two keyless rows", rows)
	}

	reject.Store(true)
	setSeedKeys(t, "k3", "k3")
	err := SeedDevProviders(context.Background(), api, zerolog.Nop())
	if err == nil {
		t.Fatal("re-seed whose probe is rejected succeeded, want an error")
	}
	for _, want := range []string{"Dev (OpenAI)", "400", "rejected"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to name %q", err, want)
		}
	}
	if rows = listProviders(t, api); len(rows) != 2 || rows[0].ID != firstOpenAI || rows[0].HasKey {
		t.Errorf("after failed re-seed providers = %+v, want the unchanged keyless row %s first", rows, firstOpenAI)
	}
}

func TestSeedProvidersProbeFailureLeavesNoRow(t *testing.T) {
	_, reject, _ := seedEnv(t, seedListing, "seed-key", "seed-key")
	reject.Store(true)

	_, sqlDB, err := newBackend(t)
	if err == nil {
		t.Fatal("seed with a rejected probe succeeded, want an error")
	}
	for _, want := range []string{"Dev (OpenAI)", "400", "rejected"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to name %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "seed-key") {
		t.Errorf("error = %q leaks the API key", err)
	}
	var rows int
	if err := sqlDB.QueryRow("SELECT count(*) FROM providers").Scan(&rows); err != nil {
		t.Fatalf("count providers: %v", err)
	}
	if rows != 0 {
		t.Errorf("providers rows = %d, want none after a failed probe", rows)
	}
}

func TestSeedProvidersEmptyListingFails(t *testing.T) {
	seedEnv(t, `{"data":[]}`, "seed-key", "seed-key")

	_, _, err := newBackend(t)
	if err == nil {
		t.Fatal("seed with an empty listing succeeded, want an error")
	}
	for _, want := range []string{"Dev (OpenAI)", "lists no models"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to name %q", err, want)
		}
	}
}

// The listing stays healthy but the prompt probe is rejected: the
// re-seed fails on the probe and the rows keep what they had.
func TestSeedProvidersRejectedProbeLeavesRowsUnchanged(t *testing.T) {
	hits, _, probeReject := seedEnv(t, seedListing, "k1", "k1")
	api := newSeededBackend(t)
	rows := listProviders(t, api)
	if len(rows) != 2 {
		t.Fatalf("after boot seed providers = %+v, want two rows", rows)
	}
	firstOpenAI, firstHits := rows[0].ID, hits.Load()

	probeReject.Store(true)
	setSeedKeys(t, "k2", "k2")
	err := SeedDevProviders(context.Background(), api, zerolog.Nop())
	if err == nil {
		t.Fatal("re-seed whose prompt probe is rejected succeeded, want an error")
	}
	for _, want := range []string{"Dev (OpenAI)", "HTTP 401", "probe rejected"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to name %q", err, want)
		}
	}
	if hits.Load() == firstHits {
		t.Error("re-seed did not re-probe the listing")
	}
	rows = listProviders(t, api)
	if len(rows) != 2 || rows[0].ID != firstOpenAI || !rows[0].HasKey {
		t.Errorf("after failed re-seed providers = %+v, want the unchanged keyed row %s", rows, firstOpenAI)
	}
}

// New never reads AVA_DEV_*: with all four seed variables naming a
// live endpoint a backend still opens unseeded and never reaches it;
// seeding is the caller's explicit call.
func TestNewOpensWithoutDevSeed(t *testing.T) {
	hits, _, _ := seedEnv(t, seedListing, "seed-key", "seed-key")
	sqlDB := testdb.Open(t, true)
	api, _, _, err := New(sqlDB, zerolog.Nop(), bytes.Repeat([]byte{0x42}, 32),
		DefaultToolLimits(), "", nil, OAuthConfig{}, "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if rows := listProviders(t, api); len(rows) != 0 {
		t.Fatalf("providers = %+v, want none before an explicit seed", rows)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("New fetched the provider listing %d times, want none", n)
	}
}
