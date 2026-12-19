package catalog

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/radch-ai/ava/backend/apitypes"
)

// synthFeatured builds n distinct entries in curated order.
func synthFeatured(n int) []apitypes.CatalogServer {
	entries := make([]apitypes.CatalogServer, 0, n)
	for i := range n {
		entries = append(entries, apitypes.CatalogServer{
			Name:        fmt.Sprintf("io.demo/entry-%03d", i),
			Title:       fmt.Sprintf("Entry %03d", i),
			Description: "synthetic",
		})
	}
	return entries
}

func TestFeaturedPageWalks45EntriesInOrder(t *testing.T) {
	entries := synthFeatured(45)

	var got []string
	cursor := ""
	pages := 0
	for {
		page, err := featuredPage(entries, "", cursor, 20)
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		if page.Servers == nil {
			t.Fatal("servers must be an empty array, not null")
		}
		for _, s := range page.Servers {
			got = append(got, s.Name)
		}
		pages++
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if pages != 3 {
		t.Fatalf("pages = %d, want 3 (20/20/5)", pages)
	}
	if len(got) != 45 {
		t.Fatalf("walked %d entries, want 45", len(got))
	}
	for i, name := range got {
		if want := fmt.Sprintf("io.demo/entry-%03d", i); name != want {
			t.Fatalf("walk order broke at %d: %q, want %q", i, name, want)
		}
	}
}

func TestFeaturedPageFilterPreservesCuratedOrder(t *testing.T) {
	entries := synthFeatured(45)

	// Matches are the 010-019 decade — scattered through the list but
	// surfacing in curated order, case-insensitively over the name.
	page, err := featuredPage(entries, "ENTRY-01", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range page.Servers {
		names = append(names, s.Name)
	}
	want := []string{
		"io.demo/entry-010", "io.demo/entry-011", "io.demo/entry-012",
		"io.demo/entry-013", "io.demo/entry-014", "io.demo/entry-015",
		"io.demo/entry-016", "io.demo/entry-017", "io.demo/entry-018",
		"io.demo/entry-019",
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("filtered order = %v, want %v", names, want)
	}
	if page.NextCursor != "" {
		t.Fatalf("single page of 10 matches got cursor %q", page.NextCursor)
	}
}

func TestFeaturedPageEmptyResultIsNonNull(t *testing.T) {
	page, err := featuredPage(synthFeatured(10), "zzz-no-match", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	if page.Servers == nil || len(page.Servers) != 0 || page.NextCursor != "" {
		t.Fatalf("empty page = %+v", page)
	}
}

func TestFeaturedPageRejectsBadCursors(t *testing.T) {
	entries := synthFeatured(45)
	for _, cursor := range []string{"5", "f:0", "f:-1", "f:abc", "f:999", "f:", "r:5", "f:1e3"} {
		if _, err := featuredPage(entries, "", cursor, 20); err == nil {
			t.Errorf("cursor %q = nil error, want rejection", cursor)
		}
	}
	// A cursor equal to the match count is out of range too.
	if _, err := featuredPage(entries, "", fmt.Sprintf("f:%d", 45), 20); err == nil {
		t.Error("cursor at end = nil error, want rejection")
	}
	// Valid boundaries page normally.
	if _, err := featuredPage(entries, "", "f:40", 20); err != nil {
		t.Fatalf("last-page cursor: %v", err)
	}
}

// The handler serves the real embedded snapshot: no registry traffic,
// curated order, shared search/pagination semantics — and a registry
// that is down changes nothing for the featured source.
func TestFeaturedServesEmbeddedSnapshotWithoutRegistry(t *testing.T) {
	fake := newFakeRegistry(t, "unused")
	fake.status.Store(http.StatusBadGateway)
	svc, err := New(fake.srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	rec := do(t, svc, "/catalog/servers?source=featured")
	if rec.Code != http.StatusOK {
		t.Fatalf("featured with dead registry = %d: %s", rec.Code, body(rec))
	}
	page := decode(t, rec)
	if len(page.Servers) == 0 {
		t.Fatal("embedded snapshot served empty")
	}
	if page.Servers[0].Name != "io.github.github/github-mcp-server" {
		t.Fatalf("first entry = %q, want the manifest's first reference", page.Servers[0].Name)
	}
	// The served snapshot is shape-locked to the card contract: the
	// registry list handler carries the same lock, and the snapshot
	// must never leak a field the card does not render.
	var rawSnapshot struct {
		Servers []map[string]json.RawMessage `json:"servers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rawSnapshot); err != nil {
		t.Fatalf("decode raw body: %v", err)
	}
	allowed := map[string]bool{"name": true, "title": true, "description": true, "iconUrl": true, "oauthSupported": true}
	for i, entry := range rawSnapshot.Servers {
		for key := range entry {
			if !allowed[key] {
				t.Errorf("server %d carries non-card field %q", i, key)
			}
		}
	}
	if hits := int(fake.hits.Load()); hits != 0 {
		t.Fatalf("registry hits = %d, want 0 for featured", hits)
	}

	// The registry source keeps its failure behavior.
	rec = do(t, svc, "/catalog/servers?source=registry")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("registry source = %d, want 502", rec.Code)
	}
	if hits := int(fake.hits.Load()); hits != 1 {
		t.Fatalf("registry hits = %d, want 1", hits)
	}
}

func TestFeaturedHandlerSearchAndPaging(t *testing.T) {
	fake := newFakeRegistry(t, "unused")
	svc, err := New(fake.srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	// Case-insensitive name search over the curated list.
	rec := do(t, svc, "/catalog/servers?source=featured&search=GITHUB")
	if rec.Code != http.StatusOK {
		t.Fatalf("search = %d: %s", rec.Code, body(rec))
	}
	page := decode(t, rec)
	for _, s := range page.Servers {
		if !strings.Contains(strings.ToLower(s.Name), "github") {
			t.Fatalf("entry %q does not match search", s.Name)
		}
	}

	// limit=5 pagination walks the curated order without gaps.
	var walked []string
	cursor := ""
	for {
		target := "/catalog/servers?source=featured&limit=5"
		if cursor != "" {
			target += "&cursor=" + cursor
		}
		rec = do(t, svc, target)
		if rec.Code != http.StatusOK {
			t.Fatalf("page = %d: %s", rec.Code, body(rec))
		}
		page := decode(t, rec)
		for _, s := range page.Servers {
			walked = append(walked, s.Name)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	snapshot, err := loadFeatured()
	if err != nil {
		t.Fatal(err)
	}
	if len(walked) != len(snapshot) {
		t.Fatalf("walked %d, snapshot has %d", len(walked), len(snapshot))
	}
	for i := range snapshot {
		if walked[i] != snapshot[i].Name {
			t.Fatalf("walk diverged at %d: %q vs %q", i, walked[i], snapshot[i].Name)
		}
	}
}

func TestFeaturedHandlerRejectsUnknownSourceAndBadCursor(t *testing.T) {
	fake := newFakeRegistry(t, "unused")
	svc, err := New(fake.srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	if rec := do(t, svc, "/catalog/servers?source=glama"); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown source = %d, want 400", rec.Code)
	}
	if rec := do(t, svc, "/catalog/servers?source=featured&cursor=f:bogus"); rec.Code != http.StatusBadRequest {
		t.Fatalf("bogus featured cursor = %d, want 400", rec.Code)
	}
	if rec := do(t, svc, "/catalog/servers?source=featured&search=gi"); rec.Code != http.StatusBadRequest {
		t.Fatalf("short search = %d, want 400", rec.Code)
	}
}

// The committed manifest and snapshot must agree on identity, order and curated titles — deterministic, no network.
func TestFeaturedSnapshotMatchesManifest(t *testing.T) {
	manifestData, err := os.ReadFile("featured.json")
	if err != nil {
		t.Fatal(err)
	}
	refs, err := ParseManifest(manifestData)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := loadFeatured()
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != len(snapshot) {
		t.Fatalf("manifest has %d references, snapshot %d entries", len(refs), len(snapshot))
	}
	for i := range refs {
		if refs[i].Name != snapshot[i].Name {
			t.Fatalf("position %d: manifest %q vs snapshot %q", i, refs[i].Name, snapshot[i].Name)
		}
		if snapshot[i].OAuthSupported == nil || *snapshot[i].OAuthSupported != refs[i].OAuthSupported {
			t.Fatalf("position %d: manifest support %v vs snapshot %v", i, refs[i].OAuthSupported, snapshot[i].OAuthSupported)
		}
		if refs[i].Title != "" && snapshot[i].Title == "" {
			t.Fatalf("position %d: manifest title %q is missing from the snapshot — run just refresh-catalog", i, refs[i].Title)
		}
	}
}
