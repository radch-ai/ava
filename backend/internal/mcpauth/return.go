package mcpauth

import (
	"errors"
	"net/url"
	"strings"
)

// The return locations and outcome markers a sign-in hands the browser:
// same-origin application paths only, never a URL the request supplied.

// Reason codes: the complete set a return location may carry. Static
// words — never provider text.
const (
	ReasonDenied         = "denied"
	ReasonExpired        = "expired"
	ReasonSessionLost    = "session_lost"
	ReasonIssuerMismatch = "issuer_mismatch"
	ReasonExchangeFailed = "exchange_failed"
	ReasonVerifyFailed   = "verify_failed"
	ReasonConflict       = "conflict"
	ReasonTargetChanged  = "target_changed"
	ReasonFailed         = "failed"
)

// ErrReturnTo: the return location is not an allowed same-origin path.
var ErrReturnTo = errors.New("return location must be a plugin page path")

const maxReturnTo = 2048

// ValidateReturnTo accepts only the plugin route families the UI
// already has — the catalog grid, a catalog entry, an installed server
// — as a relative path. Anything carrying an authority, a scheme, a
// backslash, control characters or a traversal is refused: the stored
// location is where a failed sign-in sends the browser.
func ValidateReturnTo(raw string) (string, error) {
	if raw == "" || len(raw) > maxReturnTo || raw[0] != '/' {
		return "", ErrReturnTo
	}
	if strings.HasPrefix(raw, "//") || strings.ContainsAny(raw, "\\\r\n\t") {
		return "", ErrReturnTo
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host != "" || u.Scheme != "" || u.Opaque != "" || u.User != nil {
		return "", ErrReturnTo
	}
	path, err := url.PathUnescape(u.EscapedPath())
	if err != nil || !pluginPath(path) || strings.Contains(path, "\\") {
		return "", ErrReturnTo
	}
	return raw, nil
}

// pluginPath matches the allowed route families on the decoded path.
func pluginPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/plugins")
	if !ok {
		return false
	}
	if rest == "/catalog" {
		return true
	}
	for _, family := range []string{"/catalog/", "/installed/mcp/"} {
		if seg, ok := strings.CutPrefix(rest, family); ok && seg != "" && !strings.ContainsAny(seg, "/?#") {
			return seg != "." && seg != ".."
		}
	}
	return false
}

// CallbackCookieName is the per-attempt browser-binding cookie: one
// name per attempt, so two tabs never overwrite each other's binding.
func CallbackCookieName(attemptID string) string { return "ava_oauth_" + attemptID }

// ReturnURL sends the browser back to a validated location with the
// outcome marker, keeping whatever navigation data the location carries.
// name is the plugin the browser was connecting, when the target has a
// catalog identity; an installed server's page supplies its own.
func ReturnURL(returnTo, reason, name string) string {
	u, err := url.Parse(returnTo)
	if err != nil {
		return "/plugins/catalog"
	}
	query := u.Query()
	query.Set("oauth_error", reason)
	query.Del("oauth")
	query.Del("oauth_name")
	if name != "" {
		query.Set("oauth_name", name)
	}
	u.RawQuery = query.Encode()
	return u.String()
}

// InstalledURL is where a completed sign-in lands: the installed
// server's page, marked connected.
func InstalledURL(serverID string) string {
	return "/plugins/installed/mcp/" + url.PathEscape(serverID) + "?oauth=connected"
}
