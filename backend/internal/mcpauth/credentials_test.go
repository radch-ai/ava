package mcpauth

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/oauthtest"
	"github.com/radch-ai/ava/backend/internal/security"
)

// The installed grant's live source: it refreshes an expiring token
// once per generation, persists the rotation before anyone sees it,
// and refuses to serve or write once the row moved on.

// grantFixture is a server row in oauth mode with an exchanged grant.
type grantFixture struct {
	*fixture
	cred *Credential
}

// newGrantFixture installs a grant for server "helper" under its first
// generation, exchanged against the fixture provider.
func newGrantFixture(t *testing.T) *grantFixture {
	t.Helper()
	f := newFixture(t, oauthtest.WithTokenLifetime(time.Hour))
	f.seedServer("helper")
	svc := f.service(nil)
	prep, err := svc.Prepare(f.ctx, f.session, testCallback, "", "helper", "/plugins/catalog")
	if err != nil {
		t.Fatal(err)
	}
	cb, err := svc.Resolve(f.ctx, prep.State)
	if err != nil {
		t.Fatal(err)
	}
	code := f.consent(prep.AuthorizeURL).Query().Get("code")
	cred, err := svc.Exchange(f.ctx, cb, code, f.as.URL)
	if err != nil {
		t.Fatal(err)
	}
	f.install(cred, mcp.AuthModeManual, "")
	return &grantFixture{fixture: f, cred: cred}
}

func (g *grantFixture) row() db.McpServer {
	g.t.Helper()
	row, err := g.queries.GetMcpServer(g.ctx, "helper")
	if err != nil {
		g.t.Fatal(err)
	}
	return row
}

// A valid token is served as stored; an expiring one is refreshed, and
// the rotated credential is durable before it is handed out.
func TestTokenSourceRefreshesAndPersistsRotation(t *testing.T) {
	g := newGrantFixture(t)
	source, secrets, err := g.grants.Resolve(context.Background(), g.row())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	ctx := context.Background()
	if tok, err := source.Token(ctx); err != nil || tok != g.cred.AccessToken {
		t.Fatalf("fresh token err=%v matches=%v", err, tok == g.cred.AccessToken)
	}
	if g.as.RefreshCount() != 0 {
		t.Fatal("a valid token was refreshed")
	}

	g.clock.Advance(time.Hour) // past the expiry
	tok, err := source.Token(ctx)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if tok == g.cred.AccessToken || !g.as.IsValidAccessToken(tok) || g.as.RefreshCount() != 1 {
		t.Fatal("the expiring token was not replaced by one refreshed one")
	}
	stored, err := g.grants.Load(ctx, "helper")
	if err != nil || stored.AccessToken != tok || stored.RefreshToken == g.cred.RefreshToken || stored.Generation != g.cred.Generation {
		t.Fatalf("rotated credential not persisted under its generation: %v", err)
	}
	// The rotation is visible to every redaction view built around the
	// grant, before the token could reach an error or a result.
	scrubber := security.NewScrubber(nil)
	scrubber.Watch(secrets)
	marker := "[REDACTED:" + security.KnownKind + "]"
	for _, value := range []string{tok, stored.RefreshToken, g.cred.Client.ClientSecret} {
		if value == "" {
			continue
		}
		if out, _ := scrubber.ScrubString("Bearer " + value); out != "Bearer "+marker {
			t.Fatalf("a live secret survived redaction: %q", out)
		}
	}
}

// A refresh answer that omits scope keeps the recorded grant unchanged
// (RFC 6749 §5.1), rather than wiping it from the stored credential.
func TestTokenSourceKeepsScopeWhenRefreshOmitsIt(t *testing.T) {
	g := newGrantFixture(t)
	g.cred.Scope = "mcp:tools"
	g.install(g.cred, mcp.AuthModeOAuth, g.cred.Generation)
	g.grants.Retire("helper")
	source, _, err := g.grants.Resolve(context.Background(), g.row())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	g.clock.Advance(time.Hour)
	if _, err := source.Token(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	stored, err := g.grants.Load(context.Background(), "helper")
	if err != nil {
		t.Fatalf("load the rotated grant: %v", err)
	}
	if stored.Scope != "mcp:tools" {
		t.Fatalf("scope after an answer without scope = %q, want mcp:tools", stored.Scope)
	}
}

// A scrubber built before a rotation keeps redacting the values that
// rotation retired: an in-flight turn's view does not unlearn them.
func TestTokenSourceKeepsRotatedValuesRedacted(t *testing.T) {
	g := newGrantFixture(t)
	source, secrets, err := g.grants.Resolve(context.Background(), g.row())
	if err != nil {
		t.Fatal(err)
	}
	scrubber := security.NewScrubber(nil)
	scrubber.Watch(secrets)
	marker := "[REDACTED:" + security.KnownKind + "]"
	old := g.cred.AccessToken
	if out, _ := scrubber.ScrubString("Bearer " + old); out != "Bearer "+marker {
		t.Fatalf("the pre-rotation view does not redact its own token: %q", out)
	}

	g.clock.Advance(time.Hour)
	tok, err := source.Token(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"rotated-out access token": old, "live access token": tok} {
		if value == "" {
			continue
		}
		if out, _ := scrubber.ScrubString("Bearer " + value); strings.Contains(out, value) {
			t.Fatalf("%s survived the pre-existing scrubber: %q", name, out)
		}
	}
}
func TestTokenSourceConcurrentCallersShareOneRefresh(t *testing.T) {
	g := newGrantFixture(t)
	source, _, err := g.grants.Resolve(context.Background(), g.row())
	if err != nil {
		t.Fatal(err)
	}
	g.clock.Advance(time.Hour)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	tokens := make(chan string, 8)
	for range 8 {
		wg.Go(func() {
			tok, err := source.Token(context.Background())
			errs <- err
			tokens <- tok
		})
	}
	wg.Wait()
	close(errs)
	close(tokens)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent token: %v", err)
		}
	}
	first := ""
	for tok := range tokens {
		if first == "" {
			first = tok
		}
		if tok != first {
			t.Fatal("concurrent callers saw different tokens")
		}
	}
	if g.as.RefreshCount() != 1 {
		t.Fatalf("refreshes = %d, want exactly 1", g.as.RefreshCount())
	}
}

// The generation fence: a row that moved on — reauthorized, switched to
// manual, deleted, or given another destination — never receives the
// old grant's refresh, and the stale source stops for good.
func TestRefreshIsFencedOnTheCredentialGeneration(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, sqlDB execer)
	}{
		{"reauthorized", func(t *testing.T, db execer) {
			_, err := db.Exec(`UPDATE mcp_servers SET oauth_generation = 'newer' WHERE id = 'helper'`)
			if err != nil {
				t.Fatal(err)
			}
		}},
		{"switched to manual", func(t *testing.T, db execer) {
			_, err := db.Exec(`UPDATE mcp_servers SET auth_mode = 'manual', oauth_generation = '' WHERE id = 'helper'`)
			if err != nil {
				t.Fatal(err)
			}
		}},
		{"deleted", func(t *testing.T, db execer) {
			_, err := db.Exec(`DELETE FROM mcp_servers WHERE id = 'helper'`)
			if err != nil {
				t.Fatal(err)
			}
		}},
		{"another destination", func(t *testing.T, db execer) {
			_, err := db.Exec(`UPDATE mcp_servers SET url = 'https://elsewhere.example/mcp' WHERE id = 'helper'`)
			if err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newGrantFixture(t)
			source, _, err := g.grants.Resolve(context.Background(), g.row())
			if err != nil {
				t.Fatal(err)
			}
			tc.mutate(t, g.sqlDB)
			g.clock.Advance(time.Hour)
			if _, err := source.Token(context.Background()); !errors.Is(err, ErrGrantStale) {
				t.Fatalf("refresh against a moved row = %v, want ErrGrantStale", err)
			}
			// The stored grant is untouched and the source is finished.
			if _, err := g.grants.Load(context.Background(), "helper"); tc.name != "deleted" && err != nil {
				t.Fatalf("a stale refresh disturbed the stored grant: %v", err)
			}
			calls := g.as.RefreshCount()
			if _, err := source.Token(context.Background()); !errors.Is(err, ErrGrantRetired) {
				t.Fatalf("stale source kept serving: %v, want ErrGrantRetired", err)
			}
			if g.as.RefreshCount() != calls {
				t.Fatal("a retired source reached the provider again")
			}
		})
	}
}

// execer is the one store operation the fence cases need.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// Resolve binds a grant to its row: a grant under another generation or
// for another destination is stale, never silently used.
func TestResolveBindsGrantToRow(t *testing.T) {
	g := newGrantFixture(t)
	row := g.row()
	first, _, err := g.grants.Resolve(context.Background(), row)
	if err != nil {
		t.Fatalf("matching row: %v", err)
	}
	moved := row
	moved.OauthGeneration = "other"
	if _, _, err := g.grants.Resolve(context.Background(), moved); !errors.Is(err, ErrGrantStale) {
		t.Fatalf("row under another generation = %v, want ErrGrantStale", err)
	}
	other := row
	other.Url = sql.NullString{String: "https://elsewhere.example/mcp", Valid: true}
	if _, _, err := g.grants.Resolve(context.Background(), other); !errors.Is(err, ErrGrantStale) {
		t.Fatalf("row with another destination = %v, want ErrGrantStale", err)
	}
	manual := row
	manual.AuthMode = mcp.AuthModeManual
	if src, set, err := g.grants.Resolve(context.Background(), manual); err != nil || src != nil || set != nil {
		t.Fatalf("manual row resolved a grant: %v %v %v", src, set, err)
	}
	// One source is shared by every resolution of the generation.
	second, _, _ := g.grants.Resolve(context.Background(), row)
	if first != second {
		t.Fatal("one generation resolved to two live sources")
	}
}

// A credential without a refresh token simply expires: no invented
// schedule, an ordinary error, no provider contact.
func TestTokenWithoutRefreshTokenExpiresQuietly(t *testing.T) {
	g := newGrantFixture(t)
	g.cred.RefreshToken = ""
	g.install(g.cred, mcp.AuthModeOAuth, g.cred.Generation)
	g.grants.Retire("helper")
	g.clock.Advance(time.Hour)
	source, _, err := g.grants.Resolve(context.Background(), g.row())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if _, err := source.Token(context.Background()); !errors.Is(err, ErrNoRefreshToken) {
		t.Fatalf("expired token without a refresh token = %v, want ErrNoRefreshToken", err)
	}
	if g.as.RefreshCount() != 0 {
		t.Fatal("a token without a refresh token reached the provider")
	}
}

// A token without an expiry is never refreshed on a schedule, and a
// retired source serves nothing more.
func TestTokenWithoutExpiryIsNeverRefreshed(t *testing.T) {
	g := newGrantFixture(t)
	g.cred.ExpiresAtMicros = 0
	g.install(g.cred, mcp.AuthModeOAuth, g.cred.Generation)
	g.grants.Retire("helper")
	source, _, err := g.grants.Resolve(context.Background(), g.row())
	if err != nil {
		t.Fatal(err)
	}
	g.clock.Advance(365 * 24 * time.Hour)
	if tok, err := source.Token(context.Background()); err != nil || tok != g.cred.AccessToken {
		t.Fatalf("token without expiry: err=%v", err)
	}
	if g.as.RefreshCount() != 0 {
		t.Fatal("a token without an expiry was refreshed")
	}
	g.grants.Retire("helper")
	if _, err := source.Token(context.Background()); !errors.Is(err, ErrGrantRetired) {
		t.Fatalf("retired source = %v, want ErrGrantRetired", err)
	}
}

// The approval a sign-in ran under survives the sealed grant: a store
// reopened over the vault refreshes through the approved client.
func TestGrantApprovalSurvivesSealingAndRefresh(t *testing.T) {
	g := newGrantFixture(t)
	if !g.cred.AllowPrivateNetwork {
		t.Fatal("the fixture's exchange did not carry the approved destination")
	}
	var mu sync.Mutex
	type request struct {
		destination string
		allow       bool
	}
	var seen []request
	reopened := NewGrantStore(g.sqlDB, g.store, GrantOptions{
		Client: func(destination string, allow bool) (*http.Client, error) {
			mu.Lock()
			seen = append(seen, request{destination, allow})
			mu.Unlock()
			return g.as.Client(), nil
		},
		Now: g.clock.Now,
	})
	stored, err := reopened.Load(g.ctx, "helper")
	if err != nil || !stored.AllowPrivateNetwork {
		t.Fatalf("sealed grant approval = %+v, %v; want it carried", stored, err)
	}
	source, _, err := reopened.Resolve(g.ctx, g.row())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	g.clock.Advance(time.Hour)
	if _, err := source.Token(g.ctx); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if len(seen) != 1 || seen[0].destination != g.cred.TokenEndpoint || !seen[0].allow {
		t.Fatalf("refresh requests = %+v; want the token endpoint under the approval", seen)
	}
	rotated, err := reopened.Load(g.ctx, "helper")
	if err != nil || !rotated.AllowPrivateNetwork {
		t.Fatalf("rotated grant approval = %+v, %v; want it carried", rotated, err)
	}
}

// Revoking the private-destination approval after the sign-in ends the
// private approval on the grant: the live source is rebuilt under the
// public-only policy, a refresh dialed under the old approval is
// refused rather than sealed, and a public provider keeps working.
func TestGrantApprovalRevocation(t *testing.T) {
	type request struct {
		destination string
		allow       bool
	}
	newStore := func(g *grantFixture, seen *[]request) *GrantStore {
		var mu sync.Mutex
		return NewGrantStore(g.sqlDB, g.store, GrantOptions{
			Client: func(destination string, allow bool) (*http.Client, error) {
				mu.Lock()
				*seen = append(*seen, request{destination, allow})
				mu.Unlock()
				return g.as.Client(), nil
			},
			Now: g.clock.Now,
		})
	}
	revoke := func(t *testing.T, g *grantFixture) {
		t.Helper()
		if _, err := g.sqlDB.Exec(`UPDATE mcp_servers SET allow_private_network = 0 WHERE id = 'helper'`); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("resolved source refreshes public-only", func(t *testing.T) {
		g := newGrantFixture(t)
		var seen []request
		store := newStore(g, &seen)
		if _, _, err := store.Resolve(g.ctx, g.row()); err != nil {
			t.Fatalf("resolve under the approval: %v", err)
		}
		revoke(t, g)
		source, _, err := store.Resolve(g.ctx, g.row())
		if err != nil {
			t.Fatalf("resolve after revocation: %v", err)
		}
		g.clock.Advance(time.Hour)
		if _, err := source.Token(g.ctx); err != nil {
			t.Fatalf("refresh after revocation: %v", err)
		}
		if len(seen) != 1 || seen[0].allow {
			t.Fatalf("refresh requests = %+v; want the token endpoint without the approval", seen)
		}
		rotated, err := store.Load(g.ctx, "helper")
		if err != nil || rotated.AllowPrivateNetwork {
			t.Fatalf("rotated grant approval = %+v, %v; want the withdrawal sealed", rotated, err)
		}
	})

	t.Run("in-flight private refresh is refused", func(t *testing.T) {
		g := newGrantFixture(t)
		var seen []request
		store := newStore(g, &seen)
		source, _, err := store.Resolve(g.ctx, g.row())
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		revoke(t, g)
		g.clock.Advance(time.Hour)
		if _, err := source.Token(g.ctx); !errors.Is(err, ErrGrantStale) {
			t.Fatalf("private refresh after revocation = %v, want ErrGrantStale", err)
		}
		if _, err := source.Token(g.ctx); !errors.Is(err, ErrGrantRetired) {
			t.Fatalf("revoked source kept serving: %v, want ErrGrantRetired", err)
		}
		if len(seen) != 1 || !seen[0].allow {
			t.Fatalf("refresh requests = %+v; want the one approved dial", seen)
		}
		after, err := store.Load(g.ctx, "helper")
		if err != nil || !after.AllowPrivateNetwork {
			t.Fatalf("the refused refresh disturbed the stored grant: %+v, %v", after, err)
		}
	})

	t.Run("reopened store refreshes public-only", func(t *testing.T) {
		g := newGrantFixture(t)
		revoke(t, g)
		var seen []request
		store := newStore(g, &seen)
		source, _, err := store.Resolve(g.ctx, g.row())
		if err != nil {
			t.Fatalf("resolve after revocation: %v", err)
		}
		g.clock.Advance(time.Hour)
		if _, err := source.Token(g.ctx); err != nil {
			t.Fatalf("refresh after revocation: %v", err)
		}
		if len(seen) != 1 || seen[0].allow {
			t.Fatalf("refresh requests = %+v; want the token endpoint without the approval", seen)
		}
	})

	t.Run("the production client refuses the private provider", func(t *testing.T) {
		g := newGrantFixture(t)
		revoke(t, g)
		// The zero value takes the production HTTP client: the fixture's
		// loopback provider is a private destination, and a public-only
		// grant refuses it before any request leaves.
		store := NewGrantStore(g.sqlDB, g.store, GrantOptions{Now: g.clock.Now})
		source, _, err := store.Resolve(g.ctx, g.row())
		if err != nil {
			t.Fatalf("resolve after revocation: %v", err)
		}
		g.clock.Advance(time.Hour)
		before := len(g.as.Requests())
		if _, err := source.Token(g.ctx); err == nil {
			t.Fatal("a public-only refresh reached the private provider")
		}
		if after := len(g.as.Requests()); after != before {
			t.Fatalf("provider requests = %d, want %d: the refused refresh never left", after, before)
		}
		sealed, err := store.Load(g.ctx, "helper")
		if err != nil || !sealed.AllowPrivateNetwork {
			t.Fatalf("the refused refresh disturbed the stored grant: %+v, %v", sealed, err)
		}
	})
}

// The callback a grant was issued under travels with it: a reopen and a
// refresh keep the binding, while a grant sealed before callbacks were
// recorded still serves its tokens and is never guessed into a binding.
func TestGrantCallbackBinding(t *testing.T) {
	t.Run("binding survives sealing and refresh", func(t *testing.T) {
		g := newGrantFixture(t)
		sealed, err := g.grants.Load(g.ctx, "helper")
		if err != nil {
			t.Fatalf("load the sealed grant: %v", err)
		}
		if sealed.CallbackURL != testCallback.CallbackURL() ||
			sealed.ApplicationType != testCallback.ApplicationType() {
			t.Fatalf("sealed binding = %q %q; want the attempt's callback", sealed.CallbackURL, sealed.ApplicationType)
		}
		reopened := NewGrantStore(g.sqlDB, g.store, GrantOptions{
			Client: func(string, bool) (*http.Client, error) { return g.as.Client(), nil },
			Now:    g.clock.Now,
		})
		source, _, err := reopened.Resolve(g.ctx, g.row())
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		g.clock.Advance(time.Hour)
		if _, err := source.Token(g.ctx); err != nil {
			t.Fatalf("refresh: %v", err)
		}
		rotated, err := reopened.Load(g.ctx, "helper")
		if err != nil {
			t.Fatalf("load the rotated grant: %v", err)
		}
		if rotated.CallbackURL != testCallback.CallbackURL() ||
			rotated.ApplicationType != testCallback.ApplicationType() {
			t.Fatalf("rotated binding = %q %q; want it unchanged", rotated.CallbackURL, rotated.ApplicationType)
		}
		// The rotated grant still holds a client usable at its own
		// callback: a fresh prepare neither registers nor asks again.
		prep, err := g.service(nil).Prepare(g.ctx, g.session, testCallback, "", "helper", "/plugins/catalog")
		if err != nil {
			t.Fatalf("prepare after rotation: %v", err)
		}
		if prep.NeedsClient || prep.CallbackURL != testCallback.CallbackURL() || len(g.as.Clients()) != 1 {
			t.Fatalf("prepare after rotation = %+v, clients=%d; want the saved client at the same callback", prep, len(g.as.Clients()))
		}
	})

	t.Run("legacy grant serves and refreshes but is not reused", func(t *testing.T) {
		g := newGrantFixture(t)
		legacy := *g.cred
		legacy.CallbackURL, legacy.ApplicationType = "", ""
		if err := g.grants.persist(g.ctx, &legacy, false); err != nil {
			t.Fatalf("seal a legacy grant: %v", err)
		}
		reopened := NewGrantStore(g.sqlDB, g.store, GrantOptions{
			Client: func(string, bool) (*http.Client, error) { return g.as.Client(), nil },
			Now:    g.clock.Now,
		})
		source, _, err := reopened.Resolve(g.ctx, g.row())
		if err != nil {
			t.Fatalf("legacy grant resolve: %v", err)
		}
		g.clock.Advance(time.Hour)
		if _, err := source.Token(g.ctx); err != nil {
			t.Fatalf("legacy grant refresh: %v", err)
		}
		refreshed, err := reopened.Load(g.ctx, "helper")
		if err != nil {
			t.Fatalf("load the refreshed legacy grant: %v", err)
		}
		if refreshed.CallbackURL != "" || refreshed.ApplicationType != "" {
			t.Fatalf("legacy grant after refresh = %q %q; want no guessed binding", refreshed.CallbackURL, refreshed.ApplicationType)
		}

		// A fresh sign-in at the same address cannot reuse an unbound
		// saved client: it registers its own, leaving the working grant
		// untouched until a replacement commits.
		svc := g.service(nil)
		if _, err := svc.Prepare(g.ctx, g.session, testCallback, "", "helper", "/plugins/catalog"); err != nil {
			t.Fatalf("prepare over a legacy grant: %v", err)
		}
		if len(g.as.Clients()) != 2 {
			t.Fatalf("dynamic registrations = %d; want the new sign-in to register its own client", len(g.as.Clients()))
		}
		after, err := reopened.Load(g.ctx, "helper")
		if err != nil {
			t.Fatalf("load the grant after the new sign-in: %v", err)
		}
		if after.AccessToken != refreshed.AccessToken || after.CallbackURL != "" {
			t.Fatalf("the working grant changed before replacement: %+v", redacted(after))
		}
	})
}

// The production protocol client refuses plain-http endpoints outright
// and private destinations before any request reaches them.
func TestProductionClientRefusesUnapprovedDestinations(t *testing.T) {
	store := NewGrantStore(nil, nil, GrantOptions{})
	hc, err := store.client("https://auth.example.com/token", false)
	if err != nil || hc == nil {
		t.Fatalf("public https endpoint refused: %v", err)
	}
	if _, err := store.client("http://auth.example.com/token", false); err == nil {
		t.Fatal("a plain-http endpoint was accepted")
	}
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	private, err := store.client(srv.URL+"/token", false)
	if err != nil {
		t.Fatalf("client construction: %v", err)
	}
	if _, err := private.Get(srv.URL + "/token"); err == nil {
		t.Fatal("a loopback destination was reached without its approval")
	}
	if hits.Load() != 0 {
		t.Fatalf("the private destination served %d requests", hits.Load())
	}
}
