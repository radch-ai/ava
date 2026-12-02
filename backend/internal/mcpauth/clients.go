package mcpauth

// Client setup for one authorization server: RFC 7591 dynamic
// registration, HTTPS client-ID metadata documents, and explicitly
// supplied credentials. The token-endpoint auth method is always chosen
// from validated metadata or the document — never probed.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
)

// ClientSetup is one usable client identity for a token endpoint.
type ClientSetup struct {
	ClientID                string
	ClientSecret            string
	TokenEndpointAuthMethod string
}

// RegisterClient performs RFC 7591 dynamic registration against
// md.RegistrationEndpoint with the fixed ava client metadata. The
// token-endpoint auth method is chosen from the advertised list (none,
// then client_secret_post, then client_secret_basic). HTTP 201 or 200
// with a nonempty client_id succeeds; the method the answer names wins
// when ava can use it, and a client_secret is kept only for the methods
// that need one.
func RegisterClient(ctx context.Context, md *ServerMetadata, callbackURL, applicationType string, hc *http.Client) (*ClientSetup, error) {
	if md == nil {
		return nil, &ProtocolError{Code: CodeInvalidRequest}
	}
	if md.RegistrationEndpoint == "" {
		return nil, &ProtocolError{Code: CodeInvalidMetadata}
	}
	method, perr := registrationAuthMethod(md)
	if perr != nil {
		return nil, perr
	}
	payload, err := json.Marshal(map[string]any{
		"client_name":                "ava",
		"redirect_uris":              []string{callbackURL},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"application_type":           applicationType,
		"token_endpoint_auth_method": method,
	})
	if err != nil {
		return nil, &ProtocolError{Code: CodeInvalidRequest}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, md.RegistrationEndpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, &ProtocolError{Code: CodeInvalidRequest}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := noRedirect(hc).Do(req)
	if err != nil {
		return nil, networkError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, &ProtocolError{Code: CodeRegistrationRejected, StatusCode: resp.StatusCode}
	}
	body, perr := readBoundedBody(resp.Body)
	if perr != nil {
		return nil, perr
	}
	var doc struct {
		ClientID                string `json:"client_id"`
		ClientSecret            string `json:"client_secret"`
		TokenEndpointAuthMethod string `json:"token_endpoint_auth_method"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.ClientID == "" {
		return nil, &ProtocolError{Code: CodeRegistrationRejected, StatusCode: resp.StatusCode}
	}
	// The issued client must be usable by ava's token request: a method
	// it speaks, and a secret exactly when that method needs one. The
	// server decides the client's type (GitLab answers a secret-method
	// request with a public PKCE client), so its answer, not the
	// request, is what the exchange authenticates with.
	issued := method
	if doc.TokenEndpointAuthMethod != "" {
		issued = doc.TokenEndpointAuthMethod
	}
	switch issued {
	case authMethodNone:
		doc.ClientSecret = ""
	case authMethodPost, authMethodBasic:
		if doc.ClientSecret == "" {
			return nil, &ProtocolError{Code: CodeRegistrationRejected, StatusCode: resp.StatusCode}
		}
	default:
		return nil, &ProtocolError{Code: CodeRegistrationRejected, StatusCode: resp.StatusCode}
	}
	return &ClientSetup{
		ClientID:                doc.ClientID,
		ClientSecret:            doc.ClientSecret,
		TokenEndpointAuthMethod: issued,
	}, nil
}

// registrationAuthMethod picks the most private client authentication
// the server supports: none, then client_secret_post, then
// client_secret_basic.
func registrationAuthMethod(md *ServerMetadata) (string, *ProtocolError) {
	for _, method := range []string{authMethodNone, authMethodPost, authMethodBasic} {
		if md.SupportsAuthMethod(method) {
			return method, nil
		}
	}
	return "", &ProtocolError{Code: CodeInvalidMetadata}
}

// ClientFromMetadataDocument adopts a pre-registered client from an
// HTTPS client-ID metadata document, which md must advertise support
// for. A metadata document holds no secret and no signing key, so the
// client is public: the document must omit token_endpoint_auth_method
// or declare none, and the server must support none. The document's
// client_id must equal its own URL exactly, its client_name must be
// nonempty, and callbackURL must be among its redirect_uris.
func ClientFromMetadataDocument(ctx context.Context, md *ServerMetadata, documentURL, callbackURL string, hc *http.Client) (*ClientSetup, error) {
	if md == nil || !md.ClientIDMetadataDocumentSupported {
		return nil, &ProtocolError{Code: CodeInvalidMetadata}
	}
	u, err := url.Parse(documentURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, &ProtocolError{Code: CodeInvalidRequest}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, documentURL, nil)
	if err != nil {
		return nil, &ProtocolError{Code: CodeInvalidRequest}
	}
	req.Header.Set("Accept", "application/json")
	resp, err := noRedirect(hc).Do(req)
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
	var doc struct {
		ClientID                string   `json:"client_id"`
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, &ProtocolError{Code: CodeInvalidMetadata, StatusCode: resp.StatusCode}
	}
	if doc.ClientID != documentURL || doc.ClientName == "" {
		return nil, &ProtocolError{Code: CodeInvalidMetadata, StatusCode: resp.StatusCode}
	}
	if !slices.Contains(doc.RedirectURIs, callbackURL) {
		return nil, &ProtocolError{Code: CodeInvalidMetadata, StatusCode: resp.StatusCode}
	}
	if doc.TokenEndpointAuthMethod != "" && doc.TokenEndpointAuthMethod != authMethodNone {
		return nil, &ProtocolError{Code: CodeInvalidMetadata, StatusCode: resp.StatusCode}
	}
	if !md.SupportsAuthMethod(authMethodNone) {
		return nil, &ProtocolError{Code: CodeInvalidMetadata, StatusCode: resp.StatusCode}
	}
	return &ClientSetup{
		ClientID:                doc.ClientID,
		TokenEndpointAuthMethod: authMethodNone,
	}, nil
}

// SuppliedClient validates explicitly supplied credentials against the
// server metadata. An empty client ID is rejected. An empty secret
// requires none support; a secret prefers client_secret_basic, then
// client_secret_post.
func SuppliedClient(md *ServerMetadata, clientID, clientSecret string) (*ClientSetup, error) {
	if md == nil || clientID == "" {
		return nil, &ProtocolError{Code: CodeInvalidRequest}
	}
	if clientSecret == "" {
		if !md.SupportsAuthMethod(authMethodNone) {
			return nil, &ProtocolError{Code: CodeInvalidMetadata}
		}
		return &ClientSetup{
			ClientID:                clientID,
			TokenEndpointAuthMethod: authMethodNone,
		}, nil
	}
	for _, method := range []string{authMethodBasic, authMethodPost} {
		if md.SupportsAuthMethod(method) {
			return &ClientSetup{
				ClientID:                clientID,
				ClientSecret:            clientSecret,
				TokenEndpointAuthMethod: method,
			}, nil
		}
	}
	return nil, &ProtocolError{Code: CodeInvalidMetadata}
}
