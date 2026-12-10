package apitypes

// OAuth sign-in wire types. Secret values are write-only: a client
// secret is accepted by start and never echoed; no response ever
// carries an access or refresh token.

// PrepareOAuthRequest is POST /api/mcp/oauth/prepare's body: exactly
// one target — a catalog entry to install, an installed server to sign
// in again, or a draft the Add dialog built — and the same-origin
// plugin page a failure returns to.
type PrepareOAuthRequest struct {
	CatalogName string `json:"catalogName,omitempty"`
	ServerID    string `json:"serverId,omitempty"`
	// Request is a draft install: the dialog's own name, endpoint,
	// headers, timeout and approvals, signed in before anything is
	// stored.
	Request  *CreateMcpServerRequest `json:"request,omitempty"`
	ReturnTo string                  `json:"returnTo"`
}

// OAuthClientSetup is the advanced setup a provider without automatic
// client registration needs: the exact callback to register, and the
// issuer it is registered with.
type OAuthClientSetup struct {
	CallbackURL string `json:"callbackUrl"`
	Issuer      string `json:"issuer"`
}

// PrepareOAuthResponse is prepare's answer: an opaque attempt id and
// either the authorization URL to send the browser to, or the client
// setup start still needs.
type PrepareOAuthResponse struct {
	AttemptID string `json:"attemptId"`
	// AuthorizeURL is set when the flow can redirect now.
	AuthorizeURL string `json:"authorizeUrl,omitempty"`
	// Setup is set when client credentials must be supplied through
	// start first.
	Setup *OAuthClientSetup `json:"setup,omitempty"`
}

// StartOAuthRequest is POST /api/mcp/oauth/attempts/{id}/start's body.
// ClientSecret is write-only.
type StartOAuthRequest struct {
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret,omitempty"`
}

// StartOAuthResponse is start's answer.
type StartOAuthResponse struct {
	AuthorizeURL string `json:"authorizeUrl"`
}
