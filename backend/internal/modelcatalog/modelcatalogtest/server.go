// Package modelcatalogtest serves a fake models.dev v2 catalog for
// tests: the whole-catalog api.json, the derived index.json and
// per-id provider documents, with request counters. No test reaches
// the real models.dev.
package modelcatalogtest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Fixture describes the fake catalog's answers. APIStatus and
// IndexStatus 0 mean 200; DocStatus maps a provider id to its status
// (absent = 200).
type Fixture struct {
	API         string            // the api.json body
	APIStatus   int               // 0 = 200
	IndexStatus int               // 0 = 200
	Docs        map[string]string // provider id → document body
	DocStatus   map[string]int    // per-id status; absent = 200
}

// Server is the fake catalog behind an httptest.Server. SetDoc swaps a
// document between calls; the derived index follows on the next read.
type Server struct {
	srv *httptest.Server

	mu          sync.Mutex
	api         string
	apiStatus   int
	indexStatus int
	docs        map[string]string
	docStatus   map[string]int
	apiHits     int
	indexHits   int
	docHits     map[string]int
}

// NewServer starts the fake catalog; the server closes with the test.
func NewServer(t *testing.T, f Fixture) *Server {
	t.Helper()
	s := &Server{
		api:         f.API,
		apiStatus:   f.APIStatus,
		indexStatus: f.IndexStatus,
		docs:        make(map[string]string, len(f.Docs)),
		docStatus:   make(map[string]int, len(f.DocStatus)),
		docHits:     map[string]int{},
	}
	for id, body := range f.Docs {
		s.docs[id] = body
	}
	for id, status := range f.DocStatus {
		s.docStatus[id] = status
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

// URL is the fake's base URL, for requests a test makes itself.
func (s *Server) URL() string { return s.srv.URL }

// Client answers an http.Client whose transport routes every request to
// the fake, whatever host it names: the store always requests
// models.dev, and the path and query are all the fake reads.
func (s *Server) Client() *http.Client {
	return &http.Client{Transport: RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		clone := r.Clone(r.Context())
		clone.URL.Scheme, clone.URL.Host = "http", s.srv.Listener.Addr().String()
		return http.DefaultTransport.RoundTrip(clone)
	})}
}

// SetDoc replaces one document; the derived index hash changes with it.
func (s *Server) SetDoc(id, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.docs[id] = body
}

func (s *Server) APIHits() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.apiHits
}

func (s *Server) IndexHits() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.indexHits
}

func (s *Server) DocHits(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.docHits[id]
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/experimental/v2.0/api.json":
		s.mu.Lock()
		s.apiHits++
		body, status := s.api, s.apiStatus
		s.mu.Unlock()
		write(w, status, body)
		return
	case "/experimental/v2.0/index.json":
		s.mu.Lock()
		s.indexHits++
		body, status := s.indexJSON(), s.indexStatus
		s.mu.Unlock()
		write(w, status, body)
		return
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/experimental/v2.0/providers/"); ok {
		id = strings.TrimSuffix(id, ".json")
		s.mu.Lock()
		s.docHits[id]++
		body, has := s.docs[id]
		status := s.docStatus[id]
		s.mu.Unlock()
		if !has {
			write(w, http.StatusNotFound, `{"error":"Provider not found"}`)
			return
		}
		write(w, status, body)
		return
	}
	http.NotFound(w, r)
}

// indexJSON renders index.json from the current documents: each entry
// carries the first 16 hex chars of the document's sha256 and its byte
// length, the convention models.dev uses. Callers hold s.mu.
func (s *Server) indexJSON() string {
	type entry struct {
		ID    string `json:"id"`
		Hash  string `json:"hash"`
		Bytes int    `json:"bytes"`
	}
	index := struct {
		Version   int              `json:"version"`
		Providers map[string]entry `json:"providers"`
	}{Version: 1, Providers: make(map[string]entry, len(s.docs))}
	for id, body := range s.docs {
		sum := sha256.Sum256([]byte(body))
		index.Providers[id] = entry{ID: id, Hash: hex.EncodeToString(sum[:])[:16], Bytes: len(body)}
	}
	raw, _ := json.Marshal(index)
	return string(raw)
}

func write(w http.ResponseWriter, status int, body string) {
	if status == 0 {
		status = http.StatusOK
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// SeedURLMap writes a stored URL map into dir: what a refresh pass
// leaves behind, so a store resolves claimants without any network.
func SeedURLMap(t *testing.T, dir string, urls map[string][]string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"urls": urls})
	if err != nil {
		t.Fatalf("marshal urls.json: %v", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "urls.json"), body, 0o600); err != nil {
		t.Fatalf("write urls.json: %v", err)
	}
}

// RoundTripFunc adapts a function to http.RoundTripper, so a test can
// answer the store's requests itself.
type RoundTripFunc func(*http.Request) (*http.Response, error)

// RoundTrip implements http.RoundTripper.
func (f RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// HangingClient never answers: every request blocks until its context
// ends — a models.dev that hangs.
func HangingClient() *http.Client {
	return &http.Client{Transport: RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}
}
