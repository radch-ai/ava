package modelcatalogtest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"testing"
)

func TestServerDerivesIndexHashFromDocBytes(t *testing.T) {
	server := NewServer(t, Fixture{Docs: map[string]string{"a": "{}"}})

	resp, err := http.Get(server.URL() + "/experimental/v2.0/index.json")
	if err != nil {
		t.Fatalf("GET index.json: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("index.json status = %d, want 200", resp.StatusCode)
	}
	var index struct {
		Version   int `json:"version"`
		Providers map[string]struct {
			Hash  string `json:"hash"`
			Bytes int    `json:"bytes"`
		} `json:"providers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&index); err != nil {
		t.Fatalf("decode index.json: %v", err)
	}
	sum := sha256.Sum256([]byte("{}"))
	wantHash := hex.EncodeToString(sum[:])[:16]
	entry, ok := index.Providers["a"]
	if !ok || entry.Hash != wantHash || entry.Bytes != 2 {
		t.Errorf("index entry for a = %+v (present %v), want hash %q and 2 bytes", entry, ok, wantHash)
	}

	resp, err = http.Get(server.URL() + "/experimental/v2.0/providers/missing.json")
	if err != nil {
		t.Fatalf("GET missing document: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown provider status = %d, want 404", resp.StatusCode)
	}
}

// The store always requests models.dev; Client routes every such request
// to the fake whatever host it names, and the counters still see it.
func TestClientRoutesEveryRequestToTheFake(t *testing.T) {
	server := NewServer(t, Fixture{})
	client := server.Client()

	for _, url := range []string{"https://models.dev/experimental/v2.0/index.json", "https://other.example/experimental/v2.0/api.json"} {
		resp, err := client.Get(url)
		if err != nil {
			t.Fatalf("GET %s: %v", url, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s status = %d, want 200", url, resp.StatusCode)
		}
	}
	if server.IndexHits() != 1 || server.APIHits() != 1 {
		t.Errorf("hits = (index %d, api %d), want (1, 1)", server.IndexHits(), server.APIHits())
	}
}
