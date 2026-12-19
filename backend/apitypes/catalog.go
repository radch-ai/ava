package apitypes

// CatalogServer is one official MCP Registry entry as the catalog API
// returns it: the card's fields only. A row's remaining display facts
// ship via CatalogServerDetail, connection prefill via
// CatalogInstallTemplate — each surface carries what it renders.
type CatalogServer struct {
	Name string `json:"name"`
	// Title is the publisher's. A featured entry that published none carries
	// the curated title from featured.json instead, on either listing source.
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	IconURL     string `json:"iconUrl,omitempty"`
	// OAuthSupported reports an HTTP endpoint's advertised OAuth sign-in:
	// true/false when known, absent when unknown or not checked (registry
	// listing rows). Featured cards carry the authored snapshot value.
	OAuthSupported *bool `json:"oauthSupported,omitempty"`
}

// CatalogServerDetail is GET /api/catalog/server's body: one entry's
// complete display metadata. Version is the published server version —
// a catalog-time fact, never a claim about a running process.
type CatalogServerDetail struct {
	Name          string   `json:"name"`
	Title         string   `json:"title,omitempty"`
	Description   string   `json:"description,omitempty"`
	Transports    []string `json:"transports"` // subset of "http"|"stdio"|"sse"
	RepositoryURL string   `json:"repositoryUrl,omitempty"`
	WebsiteURL    string   `json:"websiteUrl,omitempty"`
	IconURL       string   `json:"iconUrl,omitempty"`
	Version       string   `json:"version,omitempty"`
	// OAuthSupported reports whether the selected HTTP endpoint advertises
	// OAuth sign-in: true/false when known, absent when the check was
	// inconclusive.
	OAuthSupported *bool `json:"oauthSupported,omitempty"`
}

// CatalogInstallTemplate is GET /api/catalog/install's body: the
// published installation definition behind one catalog entry. Names
// list what the registry expects the user to supply locally; values
// are never published.
type CatalogInstallTemplate struct {
	Name string `json:"name"`
	// InstallName is the display name an install starts from: the
	// entry's title when it published one, else its curated featured
	// title, else the registry name. The Add dialog prefills it; the
	// user may edit it.
	InstallName string                `json:"installName,omitempty"`
	Transports  []string              `json:"transports"`
	Remote      *CatalogRemoteInstall `json:"remote,omitempty"`
	Stdio       *CatalogStdioInstall  `json:"stdio,omitempty"`
}

type CatalogRemoteInstall struct {
	URL         string   `json:"url"`
	HeaderNames []string `json:"headerNames,omitempty"`
}

type CatalogStdioInstall struct {
	Command  string   `json:"command"`
	Args     []string `json:"args,omitempty"`
	EnvNames []string `json:"envNames,omitempty"`
}

// GetCatalogServersResponse is GET /api/catalog/servers' body: one page
// of registry entries plus the opaque cursor for the next page, if any.
type GetCatalogServersResponse struct {
	Servers    []CatalogServer `json:"servers"`
	NextCursor string          `json:"nextCursor,omitempty"`
}
