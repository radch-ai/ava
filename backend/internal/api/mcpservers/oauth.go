// OAuth sign-in for HTTP MCP servers: POST /api/mcp/oauth/prepare, POST
// /api/mcp/oauth/attempts/{id}/start and GET /api/mcp/oauth/callback.
// The protocol and the attempt lifecycle live in mcpauth; this package
// owns what a completed sign-in does to a server — verify the
// authenticated connection, then commit row, credentials and listing
// through the same path create and edit use. No browser-facing control
// lives here.
package mcpservers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/auth"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/api/catalog"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/mcpauth"
	"github.com/radch-ai/ava/backend/internal/mcpserver"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// oauthCallbackBudget bounds the whole callback — exchange, verification
// and commit — below the http.Server write deadline.
const oauthCallbackBudget = 12 * time.Second

// maxOAuthBody bounds the JSON body start reads.
const maxOAuthBody = 4 << 10

// catalogProviderMessage is the one answer a catalog entry gets when
// starting its sign-in fails: the endpoint never answered with OAuth —
// down, or simply without it — or the provider refused a later step.
// The catalog is fetched, so ava cannot know which providers
// cooperate; one message names the way forward instead of a list that
// only grows. An installed server keeps the specific errors: its
// address was chosen by hand.
const catalogProviderMessage = "ava cannot sign in to this provider automatically. " +
	"Add the server manually to configure its access yourself."

// attemptIDShape is the only path value start accepts.
var attemptIDShape = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

// Commit failures the callback maps to a reason: static wrappers around
// the underlying error, which is logged and never shown.
var (
	errOAuthVerify = errors.New("oauth connection check failed")
	errOAuthCommit = errors.New("oauth commit failed")
	errOAuthTarget = errors.New("oauth target changed before the commit")
)

// OAuthDeps is what the sign-in handlers need.
type OAuthDeps struct {
	Service  *mcpauth.Service
	Grants   *mcpauth.GrantStore
	Manager  *mcp.Manager
	SQLDB    *sql.DB
	Queries  *db.Queries
	Vault    *vault.Store
	Canceler api.Canceler
	Logger   zerolog.Logger
}

// Prepare opens a sign-in attempt for one catalog entry, installed
// server, or dialog draft and answers what the browser does next: the
// authorization URL, or the client setup the provider still needs.
func (d OAuthDeps) Prepare(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	private(w)
	sessionID, ok := auth.SessionID(r.Context())
	if !ok {
		return api.WriteError(w, http.StatusUnauthorized, "No session")
	}
	target, ok := pageTarget(w, r)
	if !ok {
		return nil
	}
	var req apitypes.PrepareOAuthRequest
	if err := decodeOAuthBody(w, r, &req, maxMcpBodyBytes); err != nil {
		return api.WriteError(w, http.StatusBadRequest, "Invalid request body")
	}
	req.CatalogName = strings.TrimSpace(req.CatalogName)
	targets := 0
	if req.CatalogName != "" {
		targets++
	}
	if req.ServerID != "" {
		targets++
	}
	if req.Request != nil {
		targets++
	}
	if targets != 1 {
		return api.WriteError(w, http.StatusBadRequest,
			"Provide exactly one of catalogName, serverId or request")
	}
	if req.CatalogName != "" && len(req.CatalogName) > catalog.MaxParamLen {
		return api.WriteError(w, http.StatusBadRequest, "Catalog name too long")
	}
	var (
		prep *mcpauth.Preparation
		err  error
	)
	if req.Request != nil {
		draft, problem := draftFromRequest(*req.Request)
		if problem != "" {
			return api.WriteError(w, http.StatusBadRequest, problem)
		}
		prep, err = d.Service.PrepareDraft(ctx, sessionID, target, draft, req.ReturnTo)
	} else {
		prep, err = d.Service.Prepare(ctx, sessionID, target, req.CatalogName, req.ServerID, req.ReturnTo)
	}
	if err != nil {
		if errors.Is(err, mcpauth.ErrDraftCatalog) {
			if errors.Is(err, catalog.ErrNotExist) {
				return api.WriteError(w, http.StatusBadRequest,
					"That plugin is no longer available in the catalog")
			}
			return api.WriteError(w, http.StatusBadGateway, "Catalog unavailable")
		}
		if (req.CatalogName != "" ||
			(req.Request != nil && strings.TrimSpace(req.Request.CatalogName) != "")) &&
			(errors.Is(err, mcpauth.ErrProvider) || errors.Is(err, mcpauth.ErrNoOAuth)) {
			return api.WriteError(w, http.StatusBadGateway, catalogProviderMessage)
		}
		return writeOAuthError(w, err)
	}
	setBindingCookie(w, prep.AttemptID, prep.Binding, target.Secure())
	resp := apitypes.PrepareOAuthResponse{
		AttemptID: prep.AttemptID,
	}
	if prep.NeedsClient {
		resp.Setup = &apitypes.OAuthClientSetup{CallbackURL: prep.CallbackURL, Issuer: prep.Issuer}
	} else {
		resp.AuthorizeURL = prep.AuthorizeURL
	}
	return api.WriteJSON(w, http.StatusOK, resp)
}

// draftFromRequest turns the Add dialog's install body into a sign-in
// draft: the same validation a create runs, the transport rule, and the
// Authorization handover — a blank header is dropped so an unchanged
// prefilled form connects, a filled one is refused because the managed
// grant owns that header. A non-empty problem is the 400 message.
func draftFromRequest(req apitypes.CreateMcpServerRequest) (mcpauth.Draft, string) {
	if problem := timeoutProblem(req.TimeoutMs); problem != "" {
		return mcpauth.Draft{}, problem
	}
	id := uuid.NewString()
	cfg, problem := createConfig(id, req)
	if problem != "" {
		return mcpauth.Draft{}, problem
	}
	if cfg.Transport != mcp.TransportHTTP {
		return mcpauth.Draft{}, "Only HTTP servers support sign-in"
	}
	for key, value := range cfg.Headers {
		if !strings.EqualFold(key, "Authorization") {
			continue
		}
		if strings.TrimSpace(value) == "" {
			delete(cfg.Headers, key)
			continue
		}
		return mcpauth.Draft{}, "The sign-in manages the Authorization header; remove it from the request."
	}
	catalogName := strings.TrimSpace(req.CatalogName)
	if len(catalogName) > catalog.MaxParamLen {
		return mcpauth.Draft{}, "Catalog name too long"
	}
	return mcpauth.Draft{
		ID: id, Name: req.Name, CatalogName: catalogName, Endpoint: cfg.URL,
		Headers: cfg.Headers, TimeoutMs: req.TimeoutMs,
		AllowPrivateNetwork: cfg.AllowPrivateNetwork, AllowPlaintext: cfg.AllowPlaintext,
	}, ""
}

// Start completes an advanced client setup and answers the authorization
// URL for the attempt it belongs to.
func (d OAuthDeps) Start(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	private(w)
	sessionID, ok := auth.SessionID(r.Context())
	if !ok {
		return api.WriteError(w, http.StatusUnauthorized, "No session")
	}
	target, ok := pageTarget(w, r)
	if !ok {
		return nil
	}
	attemptID := r.PathValue("id")
	if !attemptIDShape.MatchString(attemptID) {
		return api.WriteError(w, http.StatusNotFound, "Sign-in attempt not found")
	}
	var req apitypes.StartOAuthRequest
	if err := decodeOAuthBody(w, r, &req, maxOAuthBody); err != nil {
		return api.WriteError(w, http.StatusBadRequest, "Invalid request body")
	}
	result, err := d.Service.Start(ctx, sessionID, target, attemptID, req.ClientID, req.ClientSecret)
	if err != nil {
		return writeOAuthError(w, err)
	}
	return api.WriteJSON(w, http.StatusOK, apitypes.StartOAuthResponse{AuthorizeURL: result.AuthorizeURL})
}

// Callback is the provider's return: the one API route the session guard
// does not wrap, because it arrives cross-site without the Strict
// cookie. It validates the pending attempt — browser binding, the
// session that started it, one-time state, issuer — before anything is
// exchanged, verified or installed, and never follows a URL the request
// supplied: the browser goes back to the location stored at prepare, or
// to a static failure page when the return is not recognized at all.
func (d OAuthDeps) Callback(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), oauthCallbackBudget)
	defer cancel()
	private(w)
	q := r.URL.Query()
	for _, key := range []string{"state", "code", "error", "iss"} {
		if len(q[key]) > 1 {
			return oauthFailurePage(w)
		}
	}
	cb, err := d.Service.Resolve(ctx, q.Get("state"))
	if err != nil {
		if errors.Is(err, mcpauth.ErrAttemptNotFound) {
			return oauthFailurePage(w)
		}
		return oauthFaultPage(w, err)
	}
	// The return must arrive at the authority the attempt registered:
	// a different alias cannot consume the attempt or its cookie.
	stored, err := mcpauth.ParseCallbackURL(cb.Payload.CallbackURL)
	if err != nil || !stored.MatchesRequestHost(r.Host) {
		return oauthFailurePage(w)
	}
	clear := func() { clearBindingCookie(w, cb.Payload.AttemptID, stored.Secure()) }
	cookie, cookieErr := r.Cookie(mcpauth.CallbackCookieName(cb.Payload.AttemptID))
	if cookieErr != nil || !cb.Payload.MatchesBinding(cookie.Value) {
		clear()
		return oauthFailurePage(w)
	}
	returnTo := cb.Payload.ReturnTo
	// end ends the attempt and sends the browser back with a static
	// reason; the provider's own text never reaches the location. The
	// cleanup outlives the request but not forever: the response must
	// not outlast the write deadline on a contended store. A cleanup
	// that fails is returned for the log, the browser is still sent back.
	end := func(reason string, discard func(context.Context, *mcpauth.Callback) error) error {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		discardErr := discard(cleanupCtx, cb)
		cleanupCancel()
		clear()
		http.Redirect(w, r, mcpauth.ReturnURL(returnTo, reason, cb.Payload.Target.DisplayName()), http.StatusSeeOther)
		return discardErr
	}
	// Pre-claim failures end only a ready attempt: a claimed one may
	// belong to a callback that is mid-exchange.
	failReady := func(reason string) error { return end(reason, d.Service.DiscardReady) }
	// Post-claim failures are the owner's terminal outcome.
	fail := func(reason string) error { return end(reason, d.Service.Discard) }

	if err := d.Service.VerifySession(ctx, cb); err != nil {
		return failReady(mcpauth.ReasonSessionLost)
	}
	// The issuer is checked before the provider's error is acted on: an
	// owned failure must come from the issuer this attempt recorded.
	if err := mcpauth.ValidateIssuer(cb, q.Get("iss")); err != nil {
		return failReady(mcpauth.ReasonIssuerMismatch)
	}
	switch providerErr := q.Get("error"); {
	case providerErr == "access_denied":
		return failReady(mcpauth.ReasonDenied)
	case providerErr != "":
		return failReady(mcpauth.ReasonFailed)
	}
	// Exactly one return completes an attempt; a replay gets no
	// redirect to follow.
	if err := d.Service.Claim(ctx, cb); err != nil {
		clear()
		if errors.Is(err, mcpauth.ErrAttemptState) {
			return oauthFailurePage(w)
		}
		return oauthFaultPage(w, err)
	}
	cred, err := d.Service.Exchange(ctx, cb, q.Get("code"), q.Get("iss"))
	if err != nil {
		d.Logger.Warn().Err(err).Msg("mcp oauth exchange failed")
		switch {
		case errors.Is(err, mcpauth.ErrIssuerMismatch), errors.Is(err, mcpauth.ErrIssuer):
			return fail(mcpauth.ReasonIssuerMismatch)
		default:
			return fail(mcpauth.ReasonExchangeFailed)
		}
	}
	installedID, err := d.complete(ctx, cb, cred)
	if err != nil {
		d.Logger.Warn().Err(err).Msg("mcp oauth install failed")
		return fail(commitReason(err))
	}
	clear()
	http.Redirect(w, r, mcpauth.InstalledURL(installedID), http.StatusSeeOther)
	return nil
}

// commitReason maps a completion failure to its return reason.
func commitReason(err error) string {
	var conflict *mcpauth.PrefixConflict
	switch {
	case errors.Is(err, mcpauth.ErrSessionLost):
		return mcpauth.ReasonSessionLost
	case errors.Is(err, mcpauth.ErrAttemptState):
		return mcpauth.ReasonExpired
	case errors.As(err, &conflict):
		return mcpauth.ReasonConflict
	case errors.Is(err, errOAuthVerify):
		return mcpauth.ReasonVerifyFailed
	case errors.Is(err, errOAuthTarget), errors.Is(err, mcpserver.ErrStaleGeneration):
		return mcpauth.ReasonTargetChanged
	default:
		return mcpauth.ReasonFailed
	}
}

// complete verifies the authenticated connection and commits it: a new
// server for a catalog target, or the same installed server under a new
// credential generation. Nothing commits unless verification, the
// session fence and the row fence all pass.
func (d OAuthDeps) complete(ctx context.Context, cb *mcpauth.Callback, cred *mcpauth.Credential) (string, error) {
	target := cb.Payload.Target
	staged := d.Grants.Stage(cred)
	cfg := mcp.ServerConfig{
		ID:                  cred.ServerID,
		Transport:           mcp.TransportHTTP,
		URL:                 target.Endpoint,
		AuthMode:            mcp.AuthModeOAuth,
		OAuthGeneration:     cred.Generation,
		Tokens:              staged.Holder(),
		TokenSecrets:        staged.Secrets(),
		AllowPrivateNetwork: target.AllowPrivateNetwork,
		AllowPlaintext:      target.AllowPlaintext,
	}
	var storedEnv map[string]string
	enabled := true
	if target.Kind == mcpauth.TargetServer {
		row, err := d.Queries.GetMcpServer(ctx, cred.ServerID)
		if errors.Is(err, sql.ErrNoRows) {
			return "", errOAuthTarget
		}
		if err != nil {
			return "", fmt.Errorf("read server %q: %w", cred.ServerID, err)
		}
		if row.Transport != mcp.TransportHTTP || !row.Url.Valid || row.Url.String != target.Endpoint {
			return "", errOAuthTarget
		}
		base, err := mcpserver.ConfigStatic(ctx, row, d.Vault)
		if err != nil {
			return "", fmt.Errorf("resolve server %q: %w", cred.ServerID, err)
		}
		cfg.Timeout, cfg.AllowPrivateNetwork, cfg.AllowPlaintext =
			base.Timeout, base.AllowPrivateNetwork, base.AllowPlaintext
		if target.AllowPrivateNetwork && !base.AllowPrivateNetwork {
			// The approval was withdrawn while the attempt was pending:
			// never seal private access the server no longer has.
			return "", errOAuthTarget
		}
		storedEnv = base.Env
		// The static headers as they are now, not as they were at
		// prepare: an edit made while the sign-in was pending is kept,
		// and only the Authorization header yields to the grant.
		cfg.Headers = withoutAuthorization(base.Headers)
		enabled = row.Enabled != 0
	} else {
		// A draft install verifies — and later seals — the dialog's own
		// connection fields, exactly as the user left them.
		cfg.Headers = target.Headers
		if target.TimeoutMs != nil {
			cfg.Timeout = msDuration(*target.TimeoutMs)
		}
	}

	// Approvals a new install carries are recorded before the privilege
	// they imply is exercised: verification included. Nothing installs
	// on a rejection, so authority that never activated is withdrawn.
	newInstall := target.Kind != mcpauth.TargetServer
	// A new install's fresh row is manual with no generation; an
	// installed server is fenced on the auth it was prepared against.
	expectAuthMode, expectGeneration := mcp.AuthModeManual, ""
	if !newInstall {
		expectAuthMode, expectGeneration = target.ExpectAuthMode, target.ExpectGeneration
	}
	approved := newInstall && (cfg.AllowPrivateNetwork || cfg.AllowPlaintext)
	if approved {
		if err := approveAuthority(ctx, d.Queries, cred.ServerID, cfg.AllowPrivateNetwork, cfg.AllowPlaintext); err != nil {
			return "", fmt.Errorf("audit approvals for %q: %w", cred.ServerID, err)
		}
	}
	withdraw := func() error {
		if approved {
			return withdrawAuthority(ctx, d.Queries, cred.ServerID, cfg.AllowPrivateNetwork, cfg.AllowPlaintext)
		}
		return nil
	}

	client, err := verify(ctx, cfg)
	if err != nil {
		return "", errors.Join(fmt.Errorf("%w: %w", errOAuthVerify, err), withdraw())
	}
	adopted := false
	defer func() {
		if !adopted {
			_ = client.Close()
		}
	}()

	headerKeys := mcpserver.HeaderKeys(cfg.Headers)
	timeoutMs := sql.NullInt64{}
	if target.TimeoutMs != nil {
		timeoutMs = sql.NullInt64{Int64: *target.TimeoutMs, Valid: true}
	}
	commit := mcpserver.Commit{
		Before: func(ctx context.Context, queries *db.Queries) error {
			if err := d.Service.Fence(ctx, queries, cb); err != nil {
				return err
			}
			if !newInstall {
				// The row was read before verify ran for up to ten
				// seconds: a withdrawn approval or a switched-off
				// server in that window must fail the commit, not be
				// sealed under. This runs for disabled rows too, where
				// no publish fence follows.
				row, err := queries.GetMcpServer(ctx, cred.ServerID)
				if errors.Is(err, sql.ErrNoRows) {
					return mcpserver.ErrStaleGeneration
				}
				if err != nil {
					return fmt.Errorf("re-read server %q for the oauth commit: %w", cred.ServerID, err)
				}
				if (row.Enabled != 0) != enabled ||
					(row.AllowPrivateNetwork != 0) != cfg.AllowPrivateNetwork ||
					(row.AllowPlaintext != 0) != cfg.AllowPlaintext {
					return mcpserver.ErrStaleGeneration
				}
				return nil
			}
			snap := snapshotFor(target.Detail)
			if err := queries.CreateMcpServer(ctx, db.CreateMcpServerParams{
				ID:                   cred.ServerID,
				Name:                 target.Name,
				ToolPrefix:           target.ToolPrefix,
				Transport:            mcp.TransportHTTP,
				Command:              storedCommand(mcp.TransportHTTP, ""),
				Args:                 mcpserver.EncodeStrings(nil),
				EnvKeys:              mcpserver.EnvKeys(nil),
				ProcessAck:           storedAck(mcp.TransportHTTP, "", nil),
				Url:                  storedURL(mcp.TransportHTTP, target.Endpoint),
				HeaderKeys:           headerKeys,
				TimeoutMs:            timeoutMs,
				AllowPrivateNetwork:  boolInt(cfg.AllowPrivateNetwork),
				AllowPlaintext:       boolInt(cfg.AllowPlaintext),
				CatalogName:          snap.name,
				CatalogTitle:         snap.title,
				CatalogDescription:   snap.description,
				CatalogIconUrl:       snap.iconURL,
				CatalogTransports:    snap.transports,
				CatalogRepositoryUrl: snap.repositoryURL,
				CatalogWebsiteUrl:    snap.websiteURL,
				CatalogVersion:       snap.version,
			}); err != nil {
				if api.IsUniqueConstraint(err) {
					return &mcpauth.PrefixConflict{Prefix: target.ToolPrefix}
				}
				return fmt.Errorf("insert mcp server %q: %w", cred.ServerID, err)
			}
			// Creation is an activation, exactly like create: the record
			// commits with the row.
			return auditApproval(ctx, queries, cred.ServerID, "approve", "server_enabled")
		},
		Auth: &mcpserver.AuthCutover{
			Mode:             mcp.AuthModeOAuth,
			Generation:       cred.Generation,
			HeaderKeys:       headerKeys,
			ExpectMode:       expectAuthMode,
			ExpectGeneration: expectGeneration,
			ExpectEndpoint:   target.Endpoint,
			Write: func(ctx context.Context, queries *db.Queries) error {
				// The static blob is the snapshot verification used:
				// an edit that committed during the verify window fails
				// the cutover instead of being silently reverted.
				if !newInstall {
					stored, ok, err := storedSecretsThrough(ctx, d.Vault, queries, cred.ServerID)
					if err != nil {
						return fmt.Errorf("read static headers for %q: %w", cred.ServerID, err)
					}
					if ok && (!maps.Equal(withoutAuthorization(stored.Headers), cfg.Headers) ||
						!maps.Equal(stored.Env, storedEnv)) {
						return mcpserver.ErrStaleGeneration
					}
				}
				// The static blob always holds the effective set, even
				// empty: a reused id never inherits a header.
				if err := sealSecretsThrough(ctx, d.Vault, queries, cred.ServerID,
					mcpserver.Secrets{Headers: cfg.Headers, Env: storedEnv}); err != nil {
					return fmt.Errorf("seal static headers for %q: %w", cred.ServerID, err)
				}
				if err := d.Grants.SealThrough(ctx, queries, cred); err != nil {
					return fmt.Errorf("seal oauth grant for %q: %w", cred.ServerID, err)
				}
				if _, err := queries.DeleteMcpOAuthAttempt(ctx, cb.Payload.AttemptID); err != nil {
					return fmt.Errorf("end attempt: %w", err)
				}
				return nil
			},
		},
		EnableNewTools: newInstall,
	}
	// A disabled server saves its credentials and nothing else: no
	// listing, no live client, and enabling stays where it was.
	if enabled {
		commit.Client = client
	}
	// The lifecycle boundary stays held through adoption: the staged
	// source the verified client carries becomes the live one before a
	// concurrent operation can resolve or retire this generation.
	defer mcpserver.Lock(cred.ServerID)()
	if _, err := mcpserver.CommitVerifiedHeld(ctx, d.SQLDB, d.Vault, d.Manager, cred.ServerID, commit); err != nil {
		return "", errors.Join(fmt.Errorf("%w: %w", errOAuthCommit, err), withdraw())
	}
	adopted = commit.Client != nil
	d.Grants.Adopt(staged)
	if !newInstall && d.Canceler != nil {
		// New credentials retire the admitted work of the old connection.
		d.Canceler.CancelServerTools(cred.ServerID)
	}
	return cred.ServerID, nil
}

// pageTarget validates the single Origin header a sign-in must carry
// against the request's own authority, before any provider is
// contacted, and answers a refusal itself: the pages a browser can
// start from are exactly the addresses it can return to. A written
// refusal always reports false.
func pageTarget(w http.ResponseWriter, r *http.Request) (mcpauth.CallbackTarget, bool) {
	values := r.Header.Values("Origin")
	if len(values) != 1 {
		_ = api.WriteError(w, http.StatusForbidden, "Sign-in must start from the page's own address")
		return mcpauth.CallbackTarget{}, false
	}
	target, err := mcpauth.NewBrowserCallback(values[0], r.Host)
	if err != nil {
		if errors.Is(err, mcpauth.ErrInsecureOrigin) {
			_ = api.WriteError(w, http.StatusForbidden, "Sign-in must use HTTPS from this address")
		} else {
			_ = api.WriteError(w, http.StatusForbidden, "Sign-in must start from the page's own address")
		}
		return mcpauth.CallbackTarget{}, false
	}
	if r.TLS != nil && !target.Secure() {
		_ = api.WriteError(w, http.StatusForbidden, "Sign-in must use HTTPS from this address")
		return mcpauth.CallbackTarget{}, false
	}
	return target, true
}

// decodeOAuthBody reads one JSON body bounded by limit.
func decodeOAuthBody(w http.ResponseWriter, r *http.Request, into any, limit int64) error {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(into)
}

// private keeps sign-in responses and the callback out of caches and
// referrers: the callback URL carries the code and state.
func private(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

// setBindingCookie binds the attempt to the browser that started it:
// HttpOnly, Lax so the cross-site return carries it, scoped to the
// callback path alone, Secure on HTTPS, expiring with the attempt.
func setBindingCookie(w http.ResponseWriter, attemptID, binding string, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     mcpauth.CallbackCookieName(attemptID),
		Value:    binding,
		Path:     mcpauth.CallbackPath,
		MaxAge:   int(mcpauth.AttemptLifetime.Seconds()),
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

// clearBindingCookie expires the attempt's binding cookie.
func clearBindingCookie(w http.ResponseWriter, attemptID string, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     mcpauth.CallbackCookieName(attemptID),
		Value:    "",
		Path:     mcpauth.CallbackPath,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

// oauthFailurePage answers a return the flow cannot attribute to any
// attempt: static text, no reflected input, no redirect.
func oauthFailurePage(w http.ResponseWriter) error {
	private(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusBadRequest)
	_, err := io.WriteString(w, `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>Sign-in failed</title></head>`+
		`<body style="font-family:system-ui,sans-serif;padding:2rem;max-width:40rem">`+
		`<h1>Sign-in could not be completed</h1>`+
		`<p>This return request is not recognized or has expired. Close this tab and start again from ava.</p></body></html>`)
	return err
}

// oauthFaultPage answers a return the store could not serve: static
// text, no reflected input, no redirect. The fault goes back for the
// log.
func oauthFaultPage(w http.ResponseWriter, err error) error {
	private(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusInternalServerError)
	_, werr := io.WriteString(w, `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>Sign-in failed</title></head>`+
		`<body style="font-family:system-ui,sans-serif;padding:2rem;max-width:40rem">`+
		`<h1>Sign-in could not be completed</h1>`+
		`<p>ava could not read its sign-in state. Close this tab and start again from ava.</p></body></html>`)
	return errors.Join(werr, err)
}

// writeOAuthError maps a flow error to its answer; provider and
// storage detail stays in the log.
func writeOAuthError(w http.ResponseWriter, err error) error {
	var invalid *mcpauth.InvalidName
	var conflict *mcpauth.PrefixConflict
	switch {
	case errors.Is(err, mcpauth.ErrReturnTo):
		return api.WriteError(w, http.StatusBadRequest, "Invalid return location")
	case errors.Is(err, mcpauth.ErrNoTarget):
		return api.WriteError(w, http.StatusBadRequest, "Provide exactly one of catalogName, serverId or request")
	case errors.Is(err, mcpauth.ErrTargetNotFound):
		return api.WriteError(w, http.StatusNotFound, "That plugin or server was not found")
	case errors.Is(err, mcpauth.ErrServerTarget):
		return api.WriteError(w, http.StatusBadRequest, "Only HTTP servers support sign-in")
	case errors.Is(err, mcpauth.ErrNoEndpoint):
		return api.WriteError(w, http.StatusBadRequest,
			"This entry has no HTTP endpoint a sign-in can use; add it manually")
	case errors.As(err, &invalid):
		return api.WriteError(w, http.StatusBadRequest, invalid.Problem)
	case errors.As(err, &conflict):
		return api.WriteError(w, http.StatusConflict, prefixConflictBody(conflict.Prefix))
	case errors.Is(err, mcpauth.ErrNoOAuth):
		return api.WriteError(w, http.StatusBadRequest, "This server does not advertise OAuth sign-in")
	case errors.Is(err, mcpauth.ErrProvider):
		return api.WriteError(w, http.StatusBadGateway,
			"The sign-in provider could not be reached or refused the request")
	case errors.Is(err, mcpauth.ErrClientSetup):
		return api.WriteError(w, http.StatusBadRequest,
			"These client credentials do not match what the provider requires")
	case errors.Is(err, mcpauth.ErrAttemptBinding):
		return api.WriteError(w, http.StatusForbidden, "Sign-in attempt does not belong to this browser")
	case errors.Is(err, mcpauth.ErrAttemptState):
		return api.WriteError(w, http.StatusConflict, "Sign-in attempt is no longer pending")
	case errors.Is(err, mcpauth.ErrAttemptNotFound):
		return api.WriteError(w, http.StatusNotFound, "Sign-in attempt not found or expired")
	default:
		_ = api.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return err
	}
}
