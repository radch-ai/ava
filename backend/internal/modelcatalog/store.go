package modelcatalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
)

// safeProviderID matches the only provider ids that may name a stored
// document file: a lowercase leading alphanumeric, then lowercase
// alphanumerics, dots, underscores or hyphens. An upstream id outside
// this set never becomes a path.
var safeProviderID = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// storableProviderID reports whether an upstream provider id may name
// a stored document file: safeProviderID, and never one of the store's
// own control files, which share the directory.
func storableProviderID(id string) bool {
	if id == "urls" || id == "index" {
		return false
	}
	return safeProviderID.MatchString(id)
}

// indexCache is the persisted per-provider hash index from
// experimental/v2.0/index.json: a document whose stored bytes hash to
// the indexed value is not downloaded again.
type indexCache struct {
	Hashes map[string]string `json:"hashes"`
}

// Store keeps the models.dev provider documents under one directory:
// urls.json (the URL → provider map), index.json (per-provider hashes)
// and <provider-id>.json (each document as fetched). A nil store knows
// nothing: every method is nil-safe.
type Store struct {
	client *http.Client
	dir    string
	logger zerolog.Logger

	mu    sync.Mutex
	urls  *urlMap
	index *indexCache
	docs  map[string]*document
}

// NewStore builds a store over dir that fetches the models.dev catalog
// through client. Boot loads nothing: files are read lazily and nothing
// is fetched until Refresh or Ensure runs.
func NewStore(dir string, client *http.Client, logger zerolog.Logger) *Store {
	return &Store{
		client: client,
		dir:    dir,
		logger: logger,
		docs:   map[string]*document{},
	}
}

// For answers the claimant documents for one configured base URL. An
// Anthropic base is stored without /v1 (NormalizeBaseURL strips it)
// while messages endpoints state it, so Anthropic has two forms to try:
// the base with /v1 appended first, then the base. OpenAI bases already
// include /v1 and are matched as configured.
func (s *Store) For(baseURL string, protocol apitypes.ProviderProtocol) *Documents {
	docs := &Documents{}
	if s == nil {
		return docs
	}
	for _, id := range s.claimantsFor(baseURL, protocol) {
		if doc := s.loadDocument(id); doc != nil {
			docs.docs = append(docs.docs, doc)
		}
	}
	return docs
}

// Claimants answers the provider ids the URL map attributes to a base
// URL through either form — the base with /v1 appended, then the base
// itself — so whichever protocol the row uses, its document is among
// them. Only the map is read — no document is required, and nothing is
// fetched.
func (s *Store) Claimants(baseURL string) []string {
	return s.claimantsFor(baseURL, "")
}

// claimantsFor resolves the claimant ids from the loaded map. An
// Anthropic base is stored without /v1 (NormalizeBaseURL strips it)
// while the catalog states messages endpoints with it, so Anthropic
// looks up the /v1 form first and falls back to the base. OpenAI bases
// already include /v1 and are read as configured. protocol "" (map-only
// callers: Ensure, FetchMissing, Claimants) does not know the row's
// protocol, so it answers every id either form claims, /v1 ids first.
func (s *Store) claimantsFor(baseURL string, protocol apitypes.ProviderProtocol) []string {
	if s == nil {
		return nil
	}
	m := s.currentMap()
	if m == nil {
		return nil
	}
	if protocol == apitypes.ProviderProtocolOpenAIResponses {
		return m.claimants(baseURL)
	}
	var v1 []string
	if base := strings.TrimSuffix(baseURL, "/"); !strings.HasSuffix(base, "/v1") {
		v1 = m.claimants(base + "/v1")
	}
	if protocol == apitypes.ProviderProtocolAnthropic && len(v1) > 0 {
		return v1
	}
	ids := m.claimants(baseURL)
	if protocol == apitypes.ProviderProtocolAnthropic {
		return ids
	}
	out := v1
	for _, id := range ids {
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// Remove deletes the stored documents for the given provider ids and
// drops them from the in-memory cache. A nil store does nothing.
func (s *Store) Remove(ids ...string) {
	if s == nil {
		return
	}
	for _, id := range ids {
		if !storableProviderID(id) {
			continue
		}
		_ = os.Remove(s.docPath(id))
		s.mu.Lock()
		delete(s.docs, id)
		s.mu.Unlock()
	}
}

// Ensure makes the stored documents for one configured base URL
// current: each claimant document that is missing or whose stored bytes
// no longer hash to the index is downloaded. The stored map and index
// are read, never fetched. Every claimant is attempted: each failure is
// logged at Warn and the first is returned once the pass ends, so one
// claimant's failure never keeps the others back; a spent context ends
// the pass without logging the cancellation. What is stored stays.
// Unknown URLs, unsafe provider ids and unchanged hashes download
// nothing. A nil store does nothing.
func (s *Store) Ensure(ctx context.Context, baseURL string) error {
	return s.downloadDocuments(ctx, baseURL, false)
}

// FetchMissing downloads only the claimant documents of one configured
// base URL that are not stored: a stored document answers as is and its
// freshness is the refresh pass's business. Failure handling is
// Ensure's.
func (s *Store) FetchMissing(ctx context.Context, baseURL string) error {
	return s.downloadDocuments(ctx, baseURL, true)
}

// downloadDocuments fetches the claimant documents of one configured
// base URL that need downloading: the missing ones, and the hash-changed
// ones unless missingOnly is set.
func (s *Store) downloadDocuments(ctx context.Context, baseURL string, missingOnly bool) error {
	if s == nil {
		return nil
	}
	idx := s.currentIndex()
	var firstErr error
	for _, id := range s.claimantsFor(baseURL, "") {
		if !storableProviderID(id) {
			continue
		}
		if missingOnly {
			if s.loadDocument(id) != nil {
				continue
			}
		} else {
			want := ""
			if idx != nil {
				want = idx.Hashes[id]
			}
			if s.docUpToDate(id, want) {
				continue
			}
		}
		if err := ctx.Err(); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			break
		}
		body, err := get(ctx, s.client, providerEndpoint(id), fetchTimeout)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				s.logger.Warn().Err(err).Str("provider", id).Msg("model catalog document fetch failed")
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		doc, err := decodeDocument(id, body)
		if err != nil {
			s.logger.Warn().Err(err).Str("provider", id).Msg("model catalog document invalid")
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if err := writeFile(s.docPath(id), body); err != nil {
			s.logger.Warn().Err(err).Str("provider", id).Msg("model catalog document write failed")
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		s.mu.Lock()
		s.docs[id] = doc
		s.mu.Unlock()
	}
	return firstErr
}

// Refresh rebuilds the URL map and fetches the hash index, storing each.
// A failed download keeps what is stored; the error is non-nil only when
// no map is usable afterwards, since nothing can be looked up without
// one. An index that fails with none stored leaves every document to be
// downloaded on the next Ensure. A cancelled fetch is a stopped pass and
// logs nothing. A nil store does nothing.
func (s *Store) Refresh(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if err := s.refreshMap(ctx); err != nil {
		return err
	}
	s.refreshIndex(ctx)
	return nil
}

// refreshMap rebuilds the URL map from the whole catalog and writes
// urls.json. A failed download keeps the stored map and returns the error
// only when none exists.
func (s *Store) refreshMap(ctx context.Context) error {
	built, err := buildURLMap(ctx, s.client)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.logger.Warn().Err(err).Str("url", apiEndpoint).Msg("model catalog map refresh failed")
		}
		if s.currentMap() != nil {
			return nil
		}
		return err
	}
	raw, err := json.Marshal(built)
	if err == nil {
		err = writeFile(s.urlsPath(), raw)
	}
	if err != nil {
		s.logger.Warn().Err(err).Str("path", s.urlsPath()).Msg("model catalog map write failed")
	}
	s.mu.Lock()
	s.urls = built
	s.mu.Unlock()
	return nil
}

// refreshIndex fetches the hash index and writes index.json. A failure
// logs at Warn and keeps the stored index; a cancelled fetch is a stopped
// pass and logs nothing.
func (s *Store) refreshIndex(ctx context.Context) {
	body, err := get(ctx, s.client, indexEndpoint, fetchTimeout)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.logger.Warn().Err(err).Str("url", indexEndpoint).Msg("model catalog index refresh failed")
		}
		return
	}
	var parsed struct {
		Providers map[string]struct {
			Hash string `json:"hash"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		s.logger.Warn().Err(err).Msg("model catalog index invalid")
		return
	}
	fresh := &indexCache{Hashes: make(map[string]string, len(parsed.Providers))}
	for id, entry := range parsed.Providers {
		fresh.Hashes[id] = entry.Hash
	}
	raw, err := json.Marshal(fresh)
	if err == nil {
		err = writeFile(s.indexPath(), raw)
	}
	if err != nil {
		s.logger.Warn().Err(err).Str("path", s.indexPath()).Msg("model catalog index write failed")
	}
	s.mu.Lock()
	s.index = fresh
	s.mu.Unlock()
}

// currentIndex answers the cached index, loading index.json from disk on
// the first call. nil means no index exists yet.
func (s *Store) currentIndex() *indexCache {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.index != nil {
		return s.index
	}
	raw, err := readFile(s.indexPath())
	if err != nil {
		return nil
	}
	var idx indexCache
	if err := json.Unmarshal(raw, &idx); err != nil {
		return nil
	}
	s.index = &idx
	return s.index
}

// docUpToDate reports whether the stored document's bytes hash to the
// index's value, so an unchanged document is not downloaded again. An
// absent stored file or an empty indexed hash is never up to date.
func (s *Store) docUpToDate(id, want string) bool {
	if want == "" {
		return false
	}
	body, err := readFile(s.docPath(id))
	if err != nil {
		return false
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])[:16] == want
}

func (s *Store) docPath(id string) string {
	return filepath.Join(s.dir, id+".json")
}

func (s *Store) urlsPath() string {
	return filepath.Join(s.dir, "urls.json")
}

func (s *Store) indexPath() string {
	return filepath.Join(s.dir, "index.json")
}

// currentMap answers the cached map, loading urls.json from disk on the
// first call. nil means no map exists yet.
func (s *Store) currentMap() *urlMap {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.urls != nil {
		return s.urls
	}
	raw, err := readFile(s.urlsPath())
	if err != nil {
		return nil
	}
	var m urlMap
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	s.urls = &m
	return s.urls
}

// loadDocument answers one stored provider document, cached once
// decoded. A missing or undecodable file is a miss, never an error:
// reads never report.
func (s *Store) loadDocument(id string) *document {
	if !storableProviderID(id) {
		return nil
	}
	s.mu.Lock()
	doc, ok := s.docs[id]
	s.mu.Unlock()
	if ok {
		return doc
	}
	body, err := readFile(s.docPath(id))
	if err != nil {
		return nil
	}
	doc, err = decodeDocument(id, body)
	if err != nil {
		return nil
	}
	s.mu.Lock()
	s.docs[id] = doc
	s.mu.Unlock()
	return doc
}

// readFile reads one file, capped at catalogMaxBytes.
func readFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	body, err := io.ReadAll(io.LimitReader(file, catalogMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > catalogMaxBytes {
		return nil, fmt.Errorf("catalog file %s exceeds the size cap", filepath.Base(path))
	}
	return body, nil
}

// writeFile persists one file atomically: a reader never sees a
// half-written file. The directory is created 0700 and the file 0600.
func writeFile(path string, body []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), cacheFileMode); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
