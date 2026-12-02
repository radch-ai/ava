// Package mcpauth owns MCP OAuth protocol work: protected-resource
// discovery, authorization-server metadata, client setup, the
// token-endpoint protocol, the pending-attempt lifecycle, and the
// sealed per-connection grant. It carries no credentials of its own
// until an exchange or refresh produces them.
package mcpauth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// maxMetadataBody bounds one metadata or token document: large enough
// for any real document, small enough that a hostile endpoint cannot
// stream discovery to death.
const maxMetadataBody = 1 << 20

// initializeProbe is the smallest MCP initialize request: a server that
// wants authorization answers 401 before parsing it, which is all the
// probe needs.
const initializeProbe = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`

// ResourceInfo is the result of one strict RFC 9728 discovery pass:
// the resource exactly as the document states it, the advertised
// authorization servers, the document's scopes, and the scopes named by
// the Bearer challenge that triggered the flow.
type ResourceInfo struct {
	Resource             string
	AuthorizationServers []string
	ScopesSupported      []string
	ChallengeScopes      []string
}

// Scopes returns the scopes to request now: the challenged scopes when
// the 401 carried them, otherwise the document's scopes_supported,
// otherwise nil — scope is omitted rather than invented.
func (r *ResourceInfo) Scopes() []string {
	if len(r.ChallengeScopes) > 0 {
		return r.ChallengeScopes
	}
	return r.ScopesSupported
}

// DiscoverResource performs strict protected-resource discovery for the
// MCP server at endpoint. One unauthenticated initialize probe runs
// first; a 401 Bearer challenge may advertise a resource_metadata URL,
// which is then the only document fetched — any failure there
// (non-200, malformed body, resource mismatch, unusable authorization
// servers, or a downgrade of an HTTPS endpoint) is an error with no
// fallback. Without an advertised URL the RFC 9728 well-known locations
// are tried in order (path-inserted, then root): a 404 advances, any
// other outcome is final. A nil error always comes with a non-nil
// result whose resource matches the endpoint.
func DiscoverResource(ctx context.Context, endpoint string, hc *http.Client) (*ResourceInfo, error) {
	ep, err := parseEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	hc = noRedirect(hc)
	challenge, challenged := probeChallenge(ctx, hc, ep)
	if challenged && challenge.metadataURL != "" {
		advertisedCtx, cancel := context.WithTimeout(ctx, requestBudget)
		defer cancel()
		return fetchAdvertisedMetadata(advertisedCtx, hc, challenge.metadataURL, ep, challenge.scopes)
	}
	var challengeScopes []string
	if challenged {
		challengeScopes = challenge.scopes
	}
	for _, candidate := range wellKnownCandidates(ep) {
		candidateCtx, cancel := context.WithTimeout(ctx, requestBudget)
		info, perr := fetchResourceMetadata(candidateCtx, hc, candidate, ep, challengeScopes)
		cancel()
		if perr != nil {
			if perr.Code == CodeInvalidMetadata && perr.StatusCode == http.StatusNotFound {
				continue
			}
			return nil, perr
		}
		return info, nil
	}
	return nil, &ProtocolError{Code: CodeInvalidMetadata, StatusCode: http.StatusNotFound}
}

// Discover reports whether the MCP server at endpoint advertises OAuth
// authorization through RFC 9728 protected-resource metadata. A nil
// result means inconclusive — never "no OAuth": callers omit the
// capability instead of asserting absence. A true result requires a
// valid document naming at least one HTTPS authorization server; a bare
// 401 is not proof.
//
// hc is the caller's transport: the catalog passes its hardened probe
// client, tests pass their own. Discovery performs no caching and uses
// no credentials.
func Discover(ctx context.Context, endpoint string, hc *http.Client) (*bool, error) {
	_, err := DiscoverResource(ctx, endpoint, hc)
	if err != nil {
		return nil, err
	}
	supported := true
	return &supported, nil
}

// parseEndpoint validates the probed destination before any traffic: an
// absolute http(s) URL with a host and no URL userinfo.
func parseEndpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("invalid MCP endpoint %q", raw)
	}
	if u.User != nil {
		return nil, fmt.Errorf("credential-bearing URL userinfo is not allowed")
	}
	return u, nil
}

// bearerChallenge is the outcome of parsing one 401's Bearer challenge.
type bearerChallenge struct {
	metadataURL string
	scopes      []string
}

// probeChallenge sends one unauthenticated MCP request and parses the
// Bearer challenge of a 401 response. The response body is irrelevant
// to discovery and never read.
func probeChallenge(ctx context.Context, hc *http.Client, ep *url.URL) (bearerChallenge, bool) {
	ctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.String(), strings.NewReader(initializeProbe))
	if err != nil {
		return bearerChallenge{}, false
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return bearerChallenge{}, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusUnauthorized {
		return bearerChallenge{}, false
	}
	for _, header := range resp.Header.Values("WWW-Authenticate") {
		params := bearerChallengeParams(header)
		if len(params) == 0 {
			continue
		}
		var challenge bearerChallenge
		if v, ok := params["resource_metadata"]; ok {
			challenge.metadataURL = v
		}
		if v, ok := params["scope"]; ok {
			challenge.scopes = strings.Fields(v)
		}
		if challenge.metadataURL != "" || len(challenge.scopes) > 0 {
			return challenge, true
		}
	}
	return bearerChallenge{}, false
}

// bearerChallengeParams parses the auth-params of the first Bearer
// challenge in one WWW-Authenticate header value; the scheme
// comparison is case-insensitive, parameter names are lowercased, and a
// quoted value is unescaped. Challenges and auth-params share the
// header, so a comma outside quoted strings may end either one: a part
// whose first separator is a space starts a new challenge (its scheme
// token precedes the space), any other key=value part continues the
// current challenge.
func bearerChallengeParams(header string) map[string]string {
	var params map[string]string
	inBearer := false
	for _, part := range splitOutsideQuotes(header, ',') {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		space := strings.IndexAny(part, " \t")
		eq := strings.IndexByte(part, '=')
		if space >= 0 && (eq < 0 || space < eq) {
			if params != nil {
				return params // the first Bearer challenge is complete
			}
			inBearer = strings.EqualFold(part[:space], "bearer")
			if inBearer {
				if key, value, ok := parseAuthParam(part[space+1:]); ok {
					params = map[string]string{key: value}
				}
			}
			continue
		}
		if eq < 0 {
			inBearer = strings.EqualFold(part, "bearer")
			continue
		}
		if inBearer {
			if key, value, ok := parseAuthParam(part); ok {
				if params == nil {
					params = map[string]string{key: value}
				} else {
					params[key] = value
				}
			}
		}
	}
	return params
}

// parseAuthParam splits one key=value auth-param, lowercasing the name
// and unescaping a quoted value.
func parseAuthParam(pair string) (string, string, bool) {
	eq := strings.IndexByte(pair, '=')
	if eq < 0 {
		return "", "", false
	}
	key := strings.ToLower(strings.TrimSpace(pair[:eq]))
	if key == "" {
		return "", "", false
	}
	value := strings.TrimSpace(pair[eq+1:])
	if strings.HasPrefix(value, `"`) {
		unquoted, ok := unquoteHTTPString(value)
		if !ok {
			return "", "", false
		}
		value = unquoted
	}
	return key, value, true
}

// unquoteHTTPString unescapes one RFC 9110 §5.6.4 quoted-string: the
// backslash escapes any following octet literally, and a quote inside
// must be escaped.
func unquoteHTTPString(s string) (string, bool) {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return "", false
	}
	var b strings.Builder
	for i := 1; i < len(s)-1; i++ {
		c := s[i]
		if c == '"' {
			return "", false
		}
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		i++
		if i >= len(s)-1 {
			return "", false
		}
		b.WriteByte(s[i])
	}
	return b.String(), true
}

// splitOutsideQuotes splits on sep while ignoring separators inside
// quoted strings, honoring backslash escapes.
func splitOutsideQuotes(s string, sep byte) []string {
	var parts []string
	start := 0
	quoted, escaped := false, false
	for i := range len(s) {
		ch := s[i]
		switch {
		case escaped:
			escaped = false
		case quoted && ch == '\\':
			escaped = true
		case ch == '"':
			quoted = !quoted
		case ch == sep && !quoted:
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	return append(parts, s[start:])
}

// wellKnownCandidates orders the RFC 9728 documents to try when no URL
// is advertised: the path-inserted location before the root one.
func wellKnownCandidates(ep *url.URL) []string {
	base := ep.Scheme + "://" + ep.Host
	path := ep.EscapedPath()
	if path == "" || path == "/" {
		return []string{base + "/.well-known/oauth-protected-resource"}
	}
	return []string{
		base + "/.well-known/oauth-protected-resource" + path,
		base + "/.well-known/oauth-protected-resource",
	}
}

// fetchAdvertisedMetadata fetches the one document a challenge named.
// Its URL must be an absolute http(s) URL with a host, and must not
// downgrade an HTTPS endpoint. Any failure is final.
func fetchAdvertisedMetadata(ctx context.Context, hc *http.Client, advertised string, ep *url.URL, challengeScopes []string) (*ResourceInfo, error) {
	u, err := url.Parse(advertised)
	invalid := &ProtocolError{Code: CodeInvalidMetadata}
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") ||
		u.User != nil || u.Fragment != "" || u.RawFragment != "" || strings.Contains(advertised, "#") {
		return nil, invalid
	}
	if ep.Scheme == "https" && u.Scheme != "https" {
		return nil, invalid
	}
	info, perr := fetchResourceMetadata(ctx, hc, advertised, ep, challengeScopes)
	if perr != nil {
		return nil, perr
	}
	return info, nil
}

// fetchResourceMetadata loads and validates one protected-resource
// metadata document: 200-only, bounded, associated with the endpoint,
// and naming at least one HTTPS authorization server without a
// fragment.
func fetchResourceMetadata(ctx context.Context, hc *http.Client, metadataURL string, ep *url.URL, challengeScopes []string) (*ResourceInfo, *ProtocolError) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL, nil)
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
	var doc struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
		ScopesSupported      []string `json:"scopes_supported"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, &ProtocolError{Code: CodeInvalidMetadata, StatusCode: resp.StatusCode}
	}
	invalid := &ProtocolError{Code: CodeInvalidMetadata, StatusCode: resp.StatusCode}
	if doc.Resource == "" || !sameResource(doc.Resource, ep) {
		return nil, invalid
	}
	if len(doc.AuthorizationServers) == 0 {
		return nil, invalid
	}
	for _, issuer := range doc.AuthorizationServers {
		u, err := url.Parse(issuer)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.Fragment != "" ||
			u.RawFragment != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
			strings.Contains(issuer, "#") {
			return nil, invalid
		}
	}
	return &ResourceInfo{
		Resource:             doc.Resource,
		AuthorizationServers: doc.AuthorizationServers,
		ScopesSupported:      doc.ScopesSupported,
		ChallengeScopes:      challengeScopes,
	}, nil
}

// sameResource compares the documented resource with the probed
// endpoint per RFC 9728 §3.3: scheme and host case-insensitively, the
// path case-sensitively, and one trailing slash tolerated on either
// side. A resource identifier carries no credentials, fragment or query
// of its own (RFC 8707 §2), so a document that adds one is rejected.
func sameResource(resource string, ep *url.URL) bool {
	u, err := url.Parse(resource)
	if err != nil || u.Host == "" {
		return false
	}
	if u.User != nil || u.Fragment != "" || u.RawFragment != "" || strings.Contains(resource, "#") {
		return false
	}
	if u.RawQuery != ep.RawQuery || u.ForceQuery != ep.ForceQuery {
		return false
	}
	if !strings.EqualFold(u.Scheme, ep.Scheme) || !strings.EqualFold(u.Host, ep.Host) {
		return false
	}
	return strings.TrimSuffix(u.EscapedPath(), "/") == strings.TrimSuffix(ep.EscapedPath(), "/")
}
