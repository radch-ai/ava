package mcpauth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/oauth2"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// Service is the sign-in flow: it resolves a target, discovers its
// authorization server, sets up a client, and runs the attempt
// lifecycle through the code exchange. It never touches a server row
// or the live manager — the API layer verifies and commits.

// Request budgets: constants, not settings. The callback's own budget
// (the API layer's) sits below the http.Server write deadline.
const (
	prepareBudget = 10 * time.Second
	requestBudget = 5 * time.Second
)

// Flow errors: static text; the API layer maps them to answers.
var (
	ErrNoTarget       = errors.New("Provide exactly one of catalogName, serverId or request")
	ErrTargetNotFound = errors.New("the server or catalog entry was not found")
	ErrNoEndpoint     = errors.New("this entry has no HTTP endpoint a sign-in can use; add it manually")
	ErrNoOAuth        = errors.New("this server does not advertise OAuth sign-in")
	ErrIssuer         = errors.New("the sign-in response did not identify its issuer")
	ErrIssuerMismatch = errors.New("the sign-in response came from a different issuer")
	ErrExchangeFailed = errors.New("the sign-in provider refused the code exchange")
	ErrClientSetup    = errors.New("the client credentials do not match what this provider requires")
	ErrProvider       = errors.New("the sign-in provider could not be reached or refused the request")
	ErrServerTarget   = errors.New("only HTTP servers support sign-in")
	ErrSessionLost    = errors.New("the session that started this sign-in is no longer active")
)

// InvalidName is the name rule's answer for the name a catalog entry
// gives: Problem is the message the API layer answers with.
type InvalidName struct{ Problem string }

func (e *InvalidName) Error() string {
	return "the server name breaks the name rule: " + e.Problem
}

// PrefixConflict is the one conflict of a sign-in: another server already
// uses the tool prefix this sign-in's name generates. Prepare raises it
// before any sign-in work; the commit's insert raises it for the race
// that read cannot see.
type PrefixConflict struct{ Prefix string }

func (e *PrefixConflict) Error() string {
	return fmt.Sprintf("another server already uses the tool prefix %q", e.Prefix)
}

// SessionStore is the session check the sign-in flow needs.
type SessionStore interface {
	Verify(ctx context.Context, id string) error
	VerifyIn(ctx context.Context, queries *db.Queries, id string) error
}

// CatalogResolver resolves one catalog entry's display facts and
// install template; *catalog.Service implements it. The display facts
// come from Metadata, which never probes the entry's endpoint.
type CatalogResolver interface {
	Metadata(ctx context.Context, name string) (apitypes.CatalogServerDetail, error)
	Install(ctx context.Context, name string) (apitypes.CatalogInstallTemplate, error)
}

// Config wires a Service. The zero-value seams take production
// defaults: a hardened HTTPS client for protocol requests (private
// destinations only when the caller's approval flag says so), and no
// destination approvals for a new install.
type Config struct {
	Sessions SessionStore
	Catalog  CatalogResolver
	Grants   *GrantStore
	// Client builds the client one OAuth protocol request to
	// destination rides; allowPrivateNetwork is the target server's
	// destination approval (false for a catalog target).
	Client func(destination string, allowPrivateNetwork bool) (*http.Client, error)
	// MetadataURLs maps an exact issuer to the HTTPS client-ID metadata
	// document published for it.
	MetadataURLs map[string]string
	// NewInstallPolicy is the destination approval a catalog install
	// receives; production grants none.
	NewInstallPolicy func(endpoint string) (allowPrivateNetwork, allowPlaintext bool)
	Now              func() time.Time
}

// Service is the sign-in flow over one store.
type Service struct {
	cfg     Config
	sqlDB   *sql.DB
	queries *db.Queries
	vault   *vault.Store
	now     func() time.Time
}

// NewService builds the sign-in service over the store.
func NewService(sqlDB *sql.DB, queries *db.Queries, store *vault.Store, cfg Config) *Service {
	if cfg.Client == nil {
		cfg.Client = func(destination string, allowPrivateNetwork bool) (*http.Client, error) {
			return mcp.OAuthClient(destination, allowPrivateNetwork)
		}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{cfg: cfg, sqlDB: sqlDB, queries: queries, vault: store, now: cfg.Now}
}

// Preparation is Prepare's answer.
type Preparation struct {
	AttemptID   string
	State       string
	Binding     string // the browser-binding cookie value to set
	CallbackURL string
	Issuer      string
	// NeedsClient: advanced setup is required before Start.
	NeedsClient bool
	// AuthorizeURL is set when the flow can redirect now.
	AuthorizeURL string
	Target       Target
}

// StartResult is Start's answer.
type StartResult struct {
	AuthorizeURL string
}

// Callback is one provider return resolved to its attempt.
type Callback struct {
	Row     db.McpOauthAttempt
	Payload *AttemptPayload
}

// Prepare resolves the target and its authorization server and opens a
// short-lived attempt. Nothing is installed here.
func (s *Service) Prepare(ctx context.Context, sessionID string, callback CallbackTarget, catalogName, serverID, returnTo string) (*Preparation, error) {
	if !callback.valid() {
		return nil, ErrNoCallback
	}
	returnTo, err := ValidateReturnTo(returnTo)
	if err != nil {
		return nil, err
	}
	if (catalogName == "") == (serverID == "") {
		return nil, ErrNoTarget
	}
	s.sweep(ctx)
	target, err := s.resolveTarget(ctx, catalogName, serverID)
	if err != nil {
		return nil, err
	}
	return s.prepareTarget(ctx, sessionID, callback, target, returnTo)
}

// prepareTarget runs the provider half of a preparation for one resolved
// target: resource and authorization-server discovery, client setup and
// the sealed attempt row. Nothing is installed here.
func (s *Service) prepareTarget(ctx context.Context, sessionID string, callback CallbackTarget, target Target, returnTo string) (*Preparation, error) {
	ctx, cancel := context.WithTimeout(ctx, prepareBudget)
	defer cancel()
	probe := mcp.ProbeClient(target.Endpoint, target.AllowPrivateNetwork, target.AllowPlaintext)
	resource, err := DiscoverResource(ctx, target.Endpoint, probe)
	if err != nil {
		return nil, ErrNoOAuth
	}

	// The issuer is chosen once and bound to the attempt: the saved
	// issuer first while it is still advertised (its client setup is
	// reusable only there), then the advertised order. A broken first
	// entry does not hide a later valid one.
	var saved *Credential
	if target.Kind == TargetServer && s.cfg.Grants != nil {
		if stored, err := s.cfg.Grants.Load(ctx, target.Ref); err == nil {
			saved = stored
		}
	}
	ordered := make([]string, 0, len(resource.AuthorizationServers))
	if saved != nil {
		for _, candidate := range resource.AuthorizationServers {
			if candidate == saved.Issuer {
				ordered = append(ordered, candidate)
				break
			}
		}
	}
	for _, candidate := range resource.AuthorizationServers {
		if len(ordered) == 0 || candidate != ordered[0] {
			ordered = append(ordered, candidate)
		}
	}
	var (
		md     *ServerMetadata
		issuer string
	)
	for _, candidate := range ordered {
		metadata, err := s.metadata(ctx, candidate, target.AllowPrivateNetwork)
		if err != nil {
			continue
		}
		issuer, md = candidate, metadata
		break
	}
	if md == nil {
		return nil, ErrProvider
	}
	var client *ClientSetup
	if saved != nil && saved.Issuer == issuer &&
		saved.CallbackURL == callback.CallbackURL() &&
		saved.ApplicationType == callback.ApplicationType() {
		client = &saved.Client
	}
	if client == nil {
		var err error
		if client, err = s.setupClient(ctx, md, callback, target.AllowPrivateNetwork); err != nil {
			return nil, err
		}
	}

	state, err := NewState()
	if err != nil {
		return nil, err
	}
	id, err := randomToken(32)
	if err != nil {
		return nil, err
	}
	binding, err := randomToken(32)
	if err != nil {
		return nil, err
	}
	verifier := oauth2.GenerateVerifier()
	payload := &AttemptPayload{
		AttemptID:       id,
		State:           state,
		SessionID:       sessionID,
		BindingDigest:   digest(binding),
		Verifier:        verifier,
		CallbackURL:     callback.CallbackURL(),
		ReturnTo:        returnTo,
		Issuer:          issuer,
		Metadata:        *md,
		Resource:        resource.Resource,
		Scopes:          resource.Scopes(),
		ApplicationType: callback.ApplicationType(),
		Target:          target,
		CreatedAt:       s.now(),
	}
	prep := &Preparation{
		AttemptID: id, State: state, Binding: binding,
		CallbackURL: payload.CallbackURL, Issuer: issuer,
		Target: target,
	}
	if client == nil {
		prep.NeedsClient = true
		if err := s.createAttempt(ctx, payload, AttemptSetup); err != nil {
			return nil, err
		}
		return prep, nil
	}
	payload.Client = client
	prep.AuthorizeURL = AuthorizeURL(md, client.ClientID, payload.CallbackURL, state, verifier, payload.Resource, payload.Scopes)
	if err := s.createAttempt(ctx, payload, AttemptReady); err != nil {
		return nil, err
	}
	return prep, nil
}

// Draft is the Add dialog's own install, signed in before anything is
// stored: the fields exactly as the dialog holds them.
type Draft struct {
	ID          string
	Name        string
	CatalogName string
	Endpoint    string
	Headers     map[string]string
	TimeoutMs   *int64
	// AllowPrivateNetwork and AllowPlaintext are the approvals the
	// dialog submitted with.
	AllowPrivateNetwork bool
	AllowPlaintext      bool
}

// ErrDraftCatalog marks a draft whose catalog entry cannot be resolved
// now: the API answers it as the catalog's own unavailability.
var ErrDraftCatalog = errors.New("draft catalog entry unusable")

// PrepareDraft opens a sign-in for an unsaved install: the name rule and
// the prefix check run first — a taken prefix must not cost a provider
// round-trip — then the catalog snapshot resolves when the draft names
// an entry, and the provider work runs like any other target.
func (s *Service) PrepareDraft(ctx context.Context, sessionID string, callback CallbackTarget, d Draft, returnTo string) (*Preparation, error) {
	if !callback.valid() {
		return nil, ErrNoCallback
	}
	returnTo, err := ValidateReturnTo(returnTo)
	if err != nil {
		return nil, err
	}
	s.sweep(ctx)
	name, problem := api.CheckServerName(d.Name)
	if problem != "" {
		return nil, &InvalidName{Problem: problem}
	}
	prefix := mcp.ServerPrefix(name)
	taken, err := s.queries.McpServerPrefixTaken(ctx, prefix)
	if err != nil {
		return nil, fmt.Errorf("check tool prefix %q: %w", prefix, err)
	}
	if taken {
		return nil, &PrefixConflict{Prefix: prefix}
	}
	var detail *apitypes.CatalogServerDetail
	if d.CatalogName != "" {
		if s.cfg.Catalog == nil {
			return nil, fmt.Errorf("%w: no catalog configured", ErrDraftCatalog)
		}
		snap, err := s.cfg.Catalog.Metadata(ctx, d.CatalogName)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrDraftCatalog, err)
		}
		detail = &snap
	}
	target := Target{
		Kind: TargetDraft, Ref: d.ID, Endpoint: d.Endpoint, Name: name, ToolPrefix: prefix,
		Detail: detail, Headers: d.Headers, TimeoutMs: d.TimeoutMs,
		AllowPrivateNetwork: d.AllowPrivateNetwork, AllowPlaintext: d.AllowPlaintext,
	}
	return s.prepareTarget(ctx, sessionID, callback, target, returnTo)
}

// Start completes an advanced client setup for an owned setup attempt
// and answers the authorization URL. The transition to ready is fenced:
// a second start, another session, or an expired attempt changes nothing.
func (s *Service) Start(ctx context.Context, sessionID string, callback CallbackTarget, attemptID, clientID, clientSecret string) (*StartResult, error) {
	if !callback.valid() {
		return nil, ErrNoCallback
	}
	s.sweep(ctx)
	row, payload, err := s.loadAttempt(ctx, attemptID, sessionID)
	if err != nil {
		return nil, err
	}
	// The attempt keeps the callback it was prepared for: a sign-in
	// started from another alias cannot retarget the registered client.
	if payload.CallbackURL != callback.CallbackURL() ||
		payload.ApplicationType != callback.ApplicationType() {
		return nil, ErrAttemptBinding
	}
	if row.State != AttemptSetup || payload.Client != nil {
		return nil, ErrAttemptState
	}
	client, err := SuppliedClient(&payload.Metadata, clientID, clientSecret)
	if err != nil {
		return nil, ErrClientSetup
	}
	payload.Client = client
	if err := s.activate(ctx, attemptID, payload); err != nil {
		return nil, err
	}
	return &StartResult{AuthorizeURL: AuthorizeURL(&payload.Metadata, client.ClientID,
		payload.CallbackURL, payload.State, payload.Verifier, payload.Resource, payload.Scopes)}, nil
}

// Resolve looks up the state a provider echoed back. The caller checks
// the attempt's browser binding (AttemptPayload.MatchesBinding) before
// anything else about it is used.
func (s *Service) Resolve(ctx context.Context, state string) (*Callback, error) {
	row, payload, err := s.lookupByState(ctx, state)
	if err != nil {
		return nil, err
	}
	return &Callback{Row: row, Payload: payload}, nil
}

// VerifySession reports whether the session that started the sign-in is
// still live.
func (s *Service) VerifySession(ctx context.Context, cb *Callback) error {
	if err := s.cfg.Sessions.Verify(ctx, cb.Payload.SessionID); err != nil {
		return ErrSessionLost
	}
	return nil
}

// Claim is the single-use claim of a ready attempt.
func (s *Service) Claim(ctx context.Context, cb *Callback) error {
	return s.claim(ctx, cb.Payload.AttemptID)
}

// Fence is the check a commit transaction runs before it writes: the
// session is still live and the attempt is still the claimed, unexpired
// one — a logout or a deleted server during the exchange stops here.
func (s *Service) Fence(ctx context.Context, queries *db.Queries, cb *Callback) error {
	if err := s.cfg.Sessions.VerifyIn(ctx, queries, cb.Payload.SessionID); err != nil {
		return ErrSessionLost
	}
	row, err := queries.GetMcpOAuthAttempt(ctx, cb.Payload.AttemptID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAttemptState
	}
	if err != nil {
		return fmt.Errorf("read attempt in commit: %w", err)
	}
	if row.State != AttemptClaimed || !live(row, s.nowMicros()) {
		return ErrAttemptState
	}
	return nil
}

// ValidateIssuer checks the authorization response's iss against the
// attempt: a present value must equal the recorded issuer, and an
// advertised issuer-parameter support makes it required.
func ValidateIssuer(cb *Callback, iss string) error {
	if iss != "" && iss != cb.Payload.Issuer {
		return ErrIssuerMismatch
	}
	if cb.Payload.Metadata.AuthorizationResponseISSParameterSupported && iss == "" {
		return ErrIssuer
	}
	return nil
}

// Exchange validates the authorization response's issuer and trades its
// code for the grant the target will be installed under.
func (s *Service) Exchange(ctx context.Context, cb *Callback, code, iss string) (*Credential, error) {
	md := &cb.Payload.Metadata
	if err := ValidateIssuer(cb, iss); err != nil {
		return nil, err
	}
	if code == "" || cb.Payload.Client == nil {
		return nil, ErrExchangeFailed
	}
	hc, err := s.cfg.Client(md.TokenEndpoint, cb.Payload.Target.AllowPrivateNetwork)
	if err != nil {
		return nil, ErrProvider
	}
	exchangeCtx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	grant, err := ExchangeCode(exchangeCtx, md, cb.Payload.Client, code,
		cb.Payload.Verifier, cb.Payload.CallbackURL, cb.Payload.Resource, hc)
	if err != nil {
		return nil, ErrExchangeFailed
	}
	generation, err := newGeneration()
	if err != nil {
		return nil, err
	}
	target := cb.Payload.Target
	serverID := target.Ref
	if target.Kind == TargetCatalog {
		// A new install takes a fresh id, minted here — where a catalog
		// target first becomes a server — and everything after keys by it.
		serverID = uuid.NewString()
	}
	cred := &Credential{
		ServerID:        serverID,
		Generation:      generation,
		Resource:        cb.Payload.Resource,
		Endpoint:        target.Endpoint,
		Issuer:          cb.Payload.Issuer,
		TokenEndpoint:   md.TokenEndpoint,
		CallbackURL:     cb.Payload.CallbackURL,
		ApplicationType: cb.Payload.ApplicationType,
		Client:          *cb.Payload.Client,
		// The approval the sign-in ran under follows the grant so a
		// later refresh holds the same network policy.
		AllowPrivateNetwork: target.AllowPrivateNetwork,
		AccessToken:         grant.AccessToken,
		TokenType:           grant.TokenType,
		RefreshToken:        grant.RefreshToken,
		Scope:               grant.Scope,
	}
	if grant.ExpiresIn > 0 {
		cred.ExpiresAtMicros = s.now().Add(time.Duration(grant.ExpiresIn) * time.Second).UnixMicro()
	}
	return cred, nil
}

// Discard ends an attempt after a terminal outcome.
func (s *Service) Discard(ctx context.Context, cb *Callback) error {
	return s.discard(ctx, cb.Payload.AttemptID)
}

// DiscardReady ends a pre-claim attempt after a terminal outcome; a
// claimed one belongs to an in-flight callback.
func (s *Service) DiscardReady(ctx context.Context, cb *Callback) error {
	return s.discardReady(ctx, cb.Payload.AttemptID)
}

// metadata fetches and validates the authorization server's metadata.
func (s *Service) metadata(
	ctx context.Context,
	issuer string,
	allowPrivateNetwork bool,
) (*ServerMetadata, error) {
	hc, err := s.cfg.Client(issuer, allowPrivateNetwork)
	if err != nil {
		return nil, ErrProvider
	}
	fetchCtx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	md, err := FetchServerMetadata(fetchCtx, issuer, hc)
	if err != nil {
		return nil, ErrProvider
	}
	return md, nil
}

// setupClient obtains a client identity by the supported priority: a
// configured client-ID metadata document, then dynamic registration.
// nil means the user must supply one (advanced setup) — including when
// the provider answers registration without a usable client.
func (s *Service) setupClient(
	ctx context.Context,
	md *ServerMetadata,
	callback CallbackTarget,
	allowPrivateNetwork bool,
) (*ClientSetup, error) {
	if document, ok := s.cfg.MetadataURLs[md.Issuer]; ok && md.ClientIDMetadataDocumentSupported {
		hc, err := s.cfg.Client(document, allowPrivateNetwork)
		if err != nil {
			// The operator's mapping is unusable: never register around it.
			return nil, ErrProvider
		}
		docCtx, cancel := context.WithTimeout(ctx, requestBudget)
		client, err := ClientFromMetadataDocument(docCtx, md, document, callback.CallbackURL(), hc)
		cancel()
		if err == nil {
			return client, nil
		}
		var perr *ProtocolError
		if !errors.As(err, &perr) || perr.Code != CodeNetwork {
			// The configured document was reachable and rejected: a
			// silent dynamic registration would bypass the operator.
			return nil, ErrProvider
		}
		// A network failure falls through to registration.
	}
	if md.RegistrationEndpoint != "" {
		hc, err := s.cfg.Client(md.RegistrationEndpoint, allowPrivateNetwork)
		if err != nil {
			return nil, ErrProvider
		}
		registerCtx, cancel := context.WithTimeout(ctx, requestBudget)
		client, err := RegisterClient(registerCtx, md, callback.CallbackURL(), callback.ApplicationType(), hc)
		cancel()
		if err != nil {
			var perr *ProtocolError
			if errors.As(err, &perr) && perr.Code == CodeRegistrationRejected {
				// The provider answered, but its answer is not a client
				// ava can use: it refuses registration outright (Figma
				// answers 403 to every request), or it issues a client of
				// an unsupported kind. Automatic setup is unavailable; the
				// advanced dialog is the working path, not a failure.
				return nil, nil
			}
			return nil, ErrProvider
		}
		return client, nil
	}
	return nil, nil
}

// resolveTarget loads what a sign-in will install or reauthorize.
func (s *Service) resolveTarget(ctx context.Context, catalogName, serverID string) (Target, error) {
	if serverID != "" {
		row, err := s.queries.GetMcpServer(ctx, serverID)
		if errors.Is(err, sql.ErrNoRows) {
			return Target{}, ErrTargetNotFound
		}
		if err != nil {
			return Target{}, fmt.Errorf("read server %q: %w", serverID, err)
		}
		if row.Transport != mcp.TransportHTTP || !row.Url.Valid {
			return Target{}, ErrServerTarget
		}
		return Target{
			Kind: TargetServer, Ref: serverID, Endpoint: row.Url.String,
			AllowPrivateNetwork: row.AllowPrivateNetwork != 0,
			AllowPlaintext:      row.AllowPlaintext != 0,
			ExpectAuthMode:      row.AuthMode,
			ExpectGeneration:    row.OauthGeneration,
		}, nil
	}

	tpl, err := s.cfg.Catalog.Install(ctx, catalogName)
	if err != nil {
		return Target{}, ErrTargetNotFound
	}
	if tpl.Remote == nil || !usableEndpoint(tpl.Remote.URL) {
		return Target{}, ErrNoEndpoint
	}
	detail, err := s.cfg.Catalog.Metadata(ctx, catalogName)
	if err != nil {
		return Target{}, ErrTargetNotFound
	}
	private, plain := false, false
	if s.cfg.NewInstallPolicy != nil {
		private, plain = s.cfg.NewInstallPolicy(tpl.Remote.URL)
	}
	if u, err := url.Parse(tpl.Remote.URL); err == nil && u.Scheme == "http" && !plain {
		return Target{}, ErrNoEndpoint
	}
	// The catalog's own name, as given: the template carries the entry's
	// title, else its curated featured title, else its registry name.
	name := tpl.InstallName
	if strings.TrimSpace(name) == "" {
		name = catalogName
	}
	name, problem := api.CheckServerName(name)
	if problem != "" {
		return Target{}, &InvalidName{Problem: problem}
	}
	// The prefix is read before any sign-in work: a taken one must not
	// cost a provider discovery or an attempt.
	prefix := mcp.ServerPrefix(name)
	taken, err := s.queries.McpServerPrefixTaken(ctx, prefix)
	if err != nil {
		return Target{}, fmt.Errorf("check tool prefix %q: %w", prefix, err)
	}
	if taken {
		return Target{}, &PrefixConflict{Prefix: prefix}
	}
	return Target{
		Kind: TargetCatalog, Ref: catalogName, Endpoint: tpl.Remote.URL,
		Name: name, ToolPrefix: prefix, Detail: &detail,
		AllowPrivateNetwork: private, AllowPlaintext: plain,
	}, nil
}

// usableEndpoint accepts an absolute http(s) endpoint with a host and no
// credentials or unresolved template placeholder.
func usableEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Host != "" && u.User == nil &&
		(u.Scheme == "https" || u.Scheme == "http") && !strings.ContainsAny(raw, "{}")
}
