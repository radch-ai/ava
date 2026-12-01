package apitypes

// The Plugins sidebar's lean listing: one endpoint per surface, and this
// surface renders an entry and its global switch — nothing else.

// InstalledServerRef is one configured MCP server as the sidebar row
// needs it: identity and the global switch.
type InstalledServerRef struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
}

// InstalledToolRef is one built-in tool as the sidebar row needs it:
// identity and the global switch.
type InstalledToolRef struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
}

// GetInstalledResponse is GET /api/plugins/installed's body: the whole
// sidebar listing — servers in creation order, then built-in tools.
type GetInstalledResponse struct {
	Servers      []InstalledServerRef `json:"servers"`
	BuiltinTools []InstalledToolRef   `json:"builtinTools"`
}
