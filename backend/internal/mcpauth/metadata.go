package mcpauth

// Authorization-server metadata (RFC 8414 / OpenID Discovery): the
// candidate well-known locations in their fixed order, exact issuer
// binding, required HTTPS endpoints, and the S256 PKCE check. Endpoints
// are never guessed.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

// ServerMetadata is one validated authorization-server metadata
// document. JSON names follow RFC 8414.
type ServerMetadata struct {
	Issuer                                     string   `json:"issuer"`
	AuthorizationEndpoint                      string   `json:"authorization_endpoint"`
	TokenEndpoint                              string   `json:"token_endpoint"`
	RegistrationEndpoint                       string   `json:"registration_endpoint"`
	CodeChallengeMethodsSupported              []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethodsSupported          []string `json:"token_endpoint_auth_methods_supported"`
	ScopesSupported                            []string `json:"scopes_supported"`
	AuthorizationResponseISSParameterSupported bool     `json:"authorization_response_iss_parameter_supported"`
	ClientIDMetadataDocumentSupported          bool     `json:"client_id_metadata_document_supported"`
}

// SupportsAuthMethod reports whether the server advertises support for
// one token_endpoint_auth_method value. An absent list means only
// client_secret_basic, per RFC 8414 §2.
func (m *ServerMetadata) SupportsAuthMethod(method string) bool {
	if len(m.TokenEndpointAuthMethodsSupported) == 0 {
		return method == authMethodBasic
	}
	for _, supported := range m.TokenEndpointAuthMethodsSupported {
		if supported == method {
			return true
		}
	}
	return false
}

// FetchServerMetadata discovers and validates the metadata of the
// authorization server at issuer. For https://auth.example/tenant the
// candidates are, in order, the path-inserted RFC 8414 location, the
// path-inserted OIDC location, and tenant-path OIDC discovery; a root
// issuer tries the two root locations. A 404 advances to the next
// candidate; the first 200 document wins and is validated. The document
// issuer must equal the requested issuer exactly, and both required
// endpoints must be HTTPS. No endpoint value is ever guessed.
func FetchServerMetadata(ctx context.Context, issuer string, hc *http.Client) (*ServerMetadata, error) {
	u, err := url.Parse(issuer)
	if err != nil || u.Scheme != "https" || u.Host == "" ||
		u.Fragment != "" || u.RawFragment != "" || u.RawQuery != "" || u.ForceQuery ||
		u.User != nil {
		return nil, &ProtocolError{Code: CodeInvalidRequest}
	}
	hc = noRedirect(hc)
	for _, candidate := range serverMetadataCandidates(u, issuer) {
		md, perr := fetchServerMetadata(ctx, hc, candidate, issuer)
		if perr != nil {
			if perr.Code == CodeInvalidMetadata && perr.StatusCode == http.StatusNotFound {
				continue
			}
			return nil, perr
		}
		return md, nil
	}
	return nil, &ProtocolError{Code: CodeInvalidMetadata, StatusCode: http.StatusNotFound}
}

// serverMetadataCandidates orders the well-known locations for one
// issuer: path-inserted RFC 8414, path-inserted OIDC, then OIDC
// discovery below the issuer path. A root issuer omits the
// path-inserted forms.
func serverMetadataCandidates(u *url.URL, issuer string) []string {
	origin := "https://" + u.Host
	path := u.EscapedPath()
	var out []string
	if path == "" || path == "/" {
		out = []string{
			origin + "/.well-known/oauth-authorization-server",
			origin + "/.well-known/openid-configuration",
		}
	} else {
		out = []string{
			origin + "/.well-known/oauth-authorization-server" + path,
			origin + "/.well-known/openid-configuration" + path,
			strings.TrimSuffix(issuer, "/") + "/.well-known/openid-configuration",
		}
	}
	seen := make(map[string]struct{}, len(out))
	deduped := out[:0]
	for _, candidate := range out {
		if _, ok := seen[candidate]; ok {
			continue
		}
		seen[candidate] = struct{}{}
		deduped = append(deduped, candidate)
	}
	return deduped
}

// fetchServerMetadata loads one candidate: 200-only, bounded, exact
// issuer match, required HTTPS endpoints, and S256 PKCE support.
func fetchServerMetadata(ctx context.Context, hc *http.Client, candidate, issuer string) (*ServerMetadata, *ProtocolError) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, candidate, nil)
	if err != nil {
		return nil, &ProtocolError{Code: CodeInvalidRequest}
	}
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, networkError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, &ProtocolError{Code: CodeInvalidMetadata, StatusCode: resp.StatusCode}
	}
	body, perr := readBoundedBody(resp.Body)
	if perr != nil {
		return nil, perr
	}
	var md ServerMetadata
	if err := json.Unmarshal(body, &md); err != nil {
		return nil, &ProtocolError{Code: CodeInvalidMetadata, StatusCode: resp.StatusCode}
	}
	if md.Issuer != issuer {
		return nil, &ProtocolError{Code: CodeIssuerMismatch, StatusCode: resp.StatusCode}
	}
	if !httpsURL(md.AuthorizationEndpoint) || !httpsURL(md.TokenEndpoint) {
		return nil, &ProtocolError{Code: CodeInvalidMetadata, StatusCode: resp.StatusCode}
	}
	if md.RegistrationEndpoint != "" && !httpsURL(md.RegistrationEndpoint) {
		return nil, &ProtocolError{Code: CodeInvalidMetadata, StatusCode: resp.StatusCode}
	}
	if !supportsS256(md.CodeChallengeMethodsSupported) {
		return nil, &ProtocolError{Code: CodePKCEUnsupported, StatusCode: resp.StatusCode}
	}
	return &md, nil
}

// httpsURL reports whether raw is an absolute HTTPS URL with a host and
// no credentials or fragment: a fragment in authorization_endpoint
// would put the OAuth parameters inside it, and userinfo would send
// unintended Basic auth.
func httpsURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host != "" &&
		u.User == nil && u.Fragment == "" && u.RawFragment == "" &&
		!strings.Contains(raw, "#")
}

// supportsS256 reports whether the advertised PKCE methods include
// S256; an absent or empty list does not.
func supportsS256(methods []string) bool {
	for _, method := range methods {
		if method == "S256" {
			return true
		}
	}
	return false
}
