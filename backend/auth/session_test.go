package auth_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/radch-ai/ava/backend/auth"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// newSessionID mints a cookie-shaped session id.
func newSessionID(t *testing.T) string {
	t.Helper()
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(raw[:])
}

// newSessionFixture is the vault-backed session store over a migrated
// database the test can also open transactions on.
func newSessionFixture(t *testing.T, ephemeral bool) (*sql.DB, auth.Sessions) {
	t.Helper()
	sqlDB := testdb.Open(t, ephemeral)
	master, err := vault.NewMasterAEAD(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	store, err := vault.NewStore(sqlDB, master)
	if err != nil {
		t.Fatal(err)
	}
	return sqlDB, auth.NewVaultSessions(store)
}

// A guarded handler learns which verified session it acts for; a
// request without one never reaches it.
func TestGuardExposesSessionID(t *testing.T) {
	_, sessions := newSessionFixture(t, true)
	ctx := context.Background()
	id := newSessionID(t)
	if err := sessions.Create(ctx, id, nil); err != nil {
		t.Fatalf("create session: %v", err)
	}
	middleware, err := auth.NewMiddleware("t", sessions)
	if err != nil {
		t.Fatal(err)
	}
	handler := middleware.Authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := auth.SessionID(r.Context())
		if !ok {
			http.Error(w, "no session id", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(got))
	}), "")

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.AddCookie(&http.Cookie{Name: "ava_session", Value: id})
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != id {
		t.Fatalf("guarded request: %d %q; want the session id", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("request without a session = %d, want 401", rec.Code)
	}
}

// The public-route exception is an exact method-and-path match; every
// neighboring route and method stays behind the guard.
func TestPublicRoutesBypassOnlyExactMatch(t *testing.T) {
	_, sessions := newSessionFixture(t, true)
	id := newSessionID(t)
	if err := sessions.Create(context.Background(), id, nil); err != nil {
		t.Fatal(err)
	}
	middleware, err := auth.NewMiddleware("t", sessions)
	if err != nil {
		t.Fatal(err)
	}
	api := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	handler := middleware.Authenticate(api, "GET /public/x")

	cases := []struct {
		method, path string
		cookie       bool
		want         int
	}{
		{http.MethodGet, "/public/x", false, http.StatusOK},
		{http.MethodGet, "/public/x", true, http.StatusOK},
		{http.MethodHead, "/public/x", false, http.StatusMethodNotAllowed},
		{http.MethodPost, "/public/x", false, http.StatusUnauthorized},
		{http.MethodGet, "/public/x/y", false, http.StatusUnauthorized},
		{http.MethodGet, "/public", false, http.StatusUnauthorized},
		{http.MethodGet, "/public/x/", false, http.StatusUnauthorized},
		{http.MethodGet, "/other", false, http.StatusUnauthorized},
		{http.MethodGet, "/other", true, http.StatusOK},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		if tc.cookie {
			req.AddCookie(&http.Cookie{Name: "ava_session", Value: id})
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("%s %s (cookie=%v) = %d, want %d", tc.method, tc.path, tc.cookie, rec.Code, tc.want)
		}
	}
}

// The transactional session check reads the store through the caller's
// transaction: a session revoked before the transaction began is not
// live inside it, so a sign-in cannot activate for a logged-out user.
func TestVerifyInSeesRevokedSession(t *testing.T) {
	sqlDB, sessions := newSessionFixture(t, false)
	ctx := context.Background()
	live, revoked := newSessionID(t), newSessionID(t)
	for _, id := range []string{live, revoked} {
		if err := sessions.Create(ctx, id, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := sessions.Revoke(ctx, revoked); err != nil {
		t.Fatal(err)
	}

	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	queries := db.New(tx)
	if err := sessions.VerifyIn(ctx, queries, live); err != nil {
		t.Fatalf("live session inside the transaction: %v", err)
	}
	if err := sessions.VerifyIn(ctx, queries, revoked); !errors.Is(err, vault.ErrNotFound) {
		t.Fatalf("revoked session inside the transaction = %v, want ErrNotFound", err)
	}
}
