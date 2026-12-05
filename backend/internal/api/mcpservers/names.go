package mcpservers

// MCP server names are ASCII letters and digits with single spaces
// between words, slugged to a lowercase-hyphen id. Only MCP servers
// derive their id from the name: the slug keys vault entries, catalog
// tool ids and the client manager.

import (
	"regexp"
	"strings"
)

// validServerNameRE: ASCII letters, digits and single spaces between
// words, tested on the trimmed name.
var validServerNameRE = regexp.MustCompile(`^[A-Za-z0-9]+(?: [A-Za-z0-9]+)*$`)

// validServerName reports whether name matches validServerNameRE.
func validServerName(name string) bool {
	return validServerNameRE.MatchString(strings.TrimSpace(name))
}

// serverSlug maps a validated name to its id: lowercase, spaces as
// hyphens. Only the shapes validServerName admits reach here, so no
// further normalization applies.
func serverSlug(name string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), " ", "-")
}
