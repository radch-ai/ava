package backend

import (
	"fmt"
	"net/url"
	"strings"
)

// OAuthConfig is the OAuth sign-in configuration the binary binds from
// the environment (AVA_MCP_OAUTH_CLIENT_METADATA_URLS). The callback
// itself is chosen per attempt from the page the user is on, so the
// zero value keeps ordinary operation.
type OAuthConfig struct {
	// ClientMetadataURLs maps an exact authorization-server issuer to
	// the HTTPS client-ID metadata document published for it.
	ClientMetadataURLs map[string]string
}

// OAuthCallbackRoute is the one API route the session guard does not
// wrap: the provider's return (mount-relative, served under
// /api/mcp/oauth/callback) arrives cross-site without the Strict
// session cookie and validates a pending attempt instead.
const OAuthCallbackRoute = "GET /mcp/oauth/callback"

// Validate answers the configuration mistakes that must fail boot: a
// client metadata mapping that could not be used.
func (c OAuthConfig) Validate() error {
	for issuer, document := range c.ClientMetadataURLs {
		issuerURL, err := url.Parse(issuer)
		if err != nil || issuerURL.Scheme != "https" || issuerURL.Host == "" ||
			issuerURL.User != nil || issuerURL.RawQuery != "" || issuerURL.ForceQuery ||
			issuerURL.Fragment != "" || issuerURL.RawFragment != "" ||
			strings.Contains(issuer, "#") {
			return fmt.Errorf("client metadata mapping: issuer %q must be a bare https url", issuer)
		}
		documentURL, err := url.Parse(document)
		if err != nil || documentURL.Scheme != "https" || documentURL.Host == "" ||
			documentURL.User != nil || documentURL.Fragment != "" ||
			documentURL.RawFragment != "" || strings.Contains(document, "#") {
			return fmt.Errorf("client metadata mapping for %q: document %q must be an https url", issuer, document)
		}
	}
	return nil
}
