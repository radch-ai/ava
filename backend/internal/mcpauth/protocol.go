package mcpauth

// Protocol-level OAuth work: sanitized protocol errors, state and
// authorization-URL construction (PKCE S256 plus the RFC 8707 resource
// parameter), and the resource-aware code-exchange and refresh requests
// with strictly selected client authentication. Provider response bodies
// never reach an error message.

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/oauth2"
)

// Protocol error codes: stable local reasons, never remote text.
const (
	CodeInvalidMetadata      = "invalid_metadata"
	CodeIssuerMismatch       = "issuer_mismatch"
	CodePKCEUnsupported      = "pkce_unsupported"
	CodeRegistrationRejected = "registration_rejected"
	CodeExchangeRejected     = "exchange_rejected"
	CodeRefreshRejected      = "refresh_rejected"
	CodeInvalidResponse      = "invalid_response"
	CodeNetwork              = "network"
	CodeResponseTooLarge     = "response_too_large"
	CodeInvalidRequest       = "invalid_request"
)

// ProtocolError is the only error shape this package returns for remote
// protocol failures. Error() is a fixed local string: response bodies,
// URLs with query strings, tokens, and secrets never appear in it.
type ProtocolError struct {
	Code       string
	StatusCode int
}

func (e *ProtocolError) Error() string { return "oauth: " + e.Code }

// Token-endpoint client authentication methods (RFC 7591 §2), selected
// explicitly from validated metadata or a client setup — never probed.
const (
	authMethodNone  = "none"
	authMethodBasic = "client_secret_basic"
	authMethodPost  = "client_secret_post"
)

// networkError converts a transport failure into the fixed network
// code. The underlying error is dropped on purpose: *url.Error text
// carries the full request URL, and a request URL may carry query
// values no caller should see.
func networkError(error) *ProtocolError {
	return &ProtocolError{Code: CodeNetwork}
}

// noRedirect normalizes the caller's HTTP client: nil becomes
// http.DefaultClient, and a client without its own redirect policy gets
// a copy that stops at the first response. The passed client is never
// mutated, and a caller-configured policy is respected as-is.
func noRedirect(hc *http.Client) *http.Client {
	if hc == nil {
		hc = http.DefaultClient
	}
	if hc.CheckRedirect != nil {
		return hc
	}
	clone := *hc
	clone.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &clone
}

// readBoundedBody reads at most maxMetadataBody bytes and reports
// overflow instead of a truncated document.
func readBoundedBody(r io.Reader) ([]byte, *ProtocolError) {
	body, err := io.ReadAll(io.LimitReader(r, maxMetadataBody+1))
	if err != nil {
		return nil, &ProtocolError{Code: CodeNetwork}
	}
	if len(body) > maxMetadataBody {
		return nil, &ProtocolError{Code: CodeResponseTooLarge}
	}
	return body, nil
}

// NewState returns 256 bits of cryptographic randomness as unpadded
// base64url: an unpredictable OAuth state value.
func NewState() (string, error) {
	return randomToken(32)
}

// AuthorizeURL builds the provider authorization URL for an
// authorization-code + PKCE S256 request carrying the exact resource
// (RFC 8707). It is a URL, not a log line: nothing here is ever logged
// by this package.
func AuthorizeURL(md *ServerMetadata, clientID, callbackURL, state, verifier, resource string, scopes []string) string {
	if md == nil || md.AuthorizationEndpoint == "" {
		return ""
	}
	cfg := oauth2.Config{
		ClientID:    clientID,
		Endpoint:    oauth2.Endpoint{AuthURL: md.AuthorizationEndpoint, TokenURL: md.TokenEndpoint},
		RedirectURL: callbackURL,
	}
	opts := []oauth2.AuthCodeOption{
		oauth2.SetAuthURLParam("resource", resource),
		oauth2.S256ChallengeOption(verifier),
	}
	if len(scopes) > 0 {
		opts = append(opts, oauth2.SetAuthURLParam("scope", strings.Join(scopes, " ")))
	}
	return cfg.AuthCodeURL(state, opts...)
}

// Grant is one successful token-endpoint response. ExpiresIn is seconds;
// 0 means the response omitted an expiry, and none is invented.
type Grant struct {
	AccessToken  string
	TokenType    string
	RefreshToken string
	Scope        string
	ExpiresIn    int64
}

// ExchangeCode trades an authorization code for tokens. The request is a
// form POST carrying the resource and client_id, authenticated strictly
// per client.TokenEndpointAuthMethod — no style is ever retried with
// another placement.
func ExchangeCode(ctx context.Context, md *ServerMetadata, client *ClientSetup, code, verifier, callbackURL, resource string, hc *http.Client) (*Grant, error) {
	if code == "" || verifier == "" {
		return nil, &ProtocolError{Code: CodeInvalidRequest}
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"code_verifier": {verifier},
		"redirect_uri":  {callbackURL},
	}
	return tokenRequest(ctx, hc, md, client, form, resource, CodeExchangeRejected)
}

// RefreshGrant refreshes an access token. A response that omits
// refresh_token yields an empty Grant.RefreshToken; the caller keeps the
// prior value.
func RefreshGrant(ctx context.Context, md *ServerMetadata, client *ClientSetup, refreshToken, resource string, hc *http.Client) (*Grant, error) {
	if refreshToken == "" {
		return nil, &ProtocolError{Code: CodeInvalidRequest}
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	}
	return tokenRequest(ctx, hc, md, client, form, resource, CodeRefreshRejected)
}

// tokenRequest performs one token-endpoint call: shared form fields,
// strictly selected client authentication, a bounded JSON-only success
// body, and sanitized failures carrying failureCode.
func tokenRequest(ctx context.Context, hc *http.Client, md *ServerMetadata, client *ClientSetup, form url.Values, resource, failureCode string) (*Grant, error) {
	if md == nil || md.TokenEndpoint == "" {
		return nil, &ProtocolError{Code: CodeInvalidRequest}
	}
	if client == nil || client.ClientID == "" {
		return nil, &ProtocolError{Code: CodeInvalidRequest}
	}
	form.Set("resource", resource)
	switch client.TokenEndpointAuthMethod {
	case authMethodNone:
		// client_id in the body is the whole client identification.
		form.Set("client_id", client.ClientID)
	case authMethodPost:
		if client.ClientSecret == "" {
			return nil, &ProtocolError{Code: CodeInvalidRequest}
		}
		form.Set("client_id", client.ClientID)
		form.Set("client_secret", client.ClientSecret)
	case authMethodBasic:
		// The Basic header below carries both values; RFC 6749 §2.3
		// forbids a second authentication method in the same request.
		if client.ClientSecret == "" {
			return nil, &ProtocolError{Code: CodeInvalidRequest}
		}
	default:
		return nil, &ProtocolError{Code: CodeInvalidRequest}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, md.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, &ProtocolError{Code: CodeInvalidRequest}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if client.TokenEndpointAuthMethod == authMethodBasic {
		req.SetBasicAuth(url.QueryEscape(client.ClientID), url.QueryEscape(client.ClientSecret))
	}
	resp, err := noRedirect(hc).Do(req)
	if err != nil {
		return nil, networkError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, &ProtocolError{Code: failureCode, StatusCode: resp.StatusCode}
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return nil, &ProtocolError{Code: CodeInvalidResponse, StatusCode: resp.StatusCode}
	}
	body, perr := readBoundedBody(resp.Body)
	if perr != nil {
		return nil, perr
	}
	var doc struct {
		AccessToken  string          `json:"access_token"`
		TokenType    string          `json:"token_type"`
		RefreshToken string          `json:"refresh_token"`
		ExpiresInRaw json.RawMessage `json:"expires_in"`
		Scope        string          `json:"scope"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, &ProtocolError{Code: CodeInvalidResponse, StatusCode: resp.StatusCode}
	}
	if doc.AccessToken == "" {
		return nil, &ProtocolError{Code: CodeInvalidResponse, StatusCode: resp.StatusCode}
	}
	// RFC 6749 §5.1 makes token_type REQUIRED; MCP requires Bearer.
	if !strings.EqualFold(doc.TokenType, "bearer") {
		return nil, &ProtocolError{Code: CodeInvalidResponse, StatusCode: resp.StatusCode}
	}
	expiresIn, ok := parseExpiresIn(doc.ExpiresInRaw)
	if !ok {
		return nil, &ProtocolError{Code: CodeInvalidResponse, StatusCode: resp.StatusCode}
	}
	return &Grant{
		AccessToken:  doc.AccessToken,
		TokenType:    doc.TokenType,
		RefreshToken: doc.RefreshToken,
		Scope:        doc.Scope,
		ExpiresIn:    expiresIn,
	}, nil
}

// maxExpiresInSeconds bounds a token lifetime below the duration
// overflow (time.Duration seconds wrap at ~292 years); a larger answer
// is a broken provider, not a long-lived token.
const maxExpiresInSeconds = int64(10 * 365 * 24 * 60 * 60)

// parseExpiresIn accepts an absent/null field (unknown, 0), a JSON
// number, or a numeric string, and rejects anything that is not a
// 64-bit integer value, including overflow, negatives, and lifetimes no
// real provider issues.
func parseExpiresIn(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, true
	}
	var number json.Number
	if err := json.Unmarshal(raw, &number); err != nil {
		return 0, false
	}
	value, err := number.Int64()
	if err != nil || value < 0 || value > maxExpiresInSeconds {
		return 0, false
	}
	return value, true
}
