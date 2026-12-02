package mcpauth

import (
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// CallbackTarget is one sign-in attempt's provider return address: the
// exact callback registered with the provider, the OAuth application
// type it implies, and the request authority it must be reached at.
// The browser flow builds it from the page the user is on; there is no
// process-wide origin setting.
type CallbackTarget struct {
	callbackURL     string
	applicationType string
	scheme          string
	host, port      string // canonical; the port is empty when it is the scheme's default
}

// CallbackPath is the one provider-return route under the API mount.
const CallbackPath = "/api/mcp/oauth/callback"

// ErrNoCallback: the sign-in was started without a resolved callback
// (a caller mistake; the browser flow always builds one first).
var ErrNoCallback = errors.New("the sign-in callback was not resolved")

// ErrInsecureOrigin: a plain-HTTP page outside loopback cannot be a
// provider callback; the browser must open ava over HTTPS instead.
var ErrInsecureOrigin = errors.New("plain http is allowed only for a loopback origin")

// CallbackURL is the exact address the provider returns to.
func (t CallbackTarget) CallbackURL() string { return t.callbackURL }

// ApplicationType is the OAuth client type the callback implies:
// native for a loopback site, web otherwise.
func (t CallbackTarget) ApplicationType() string { return t.applicationType }

// Secure reports whether the provider returns over HTTPS.
func (t CallbackTarget) Secure() bool { return t.scheme == "https" }

// MatchesRequestHost reports whether a request's own Host names this
// callback's authority. Default ports compare equal; aliases never do.
func (t CallbackTarget) MatchesRequestHost(requestHost string) bool {
	if !t.valid() {
		return false
	}
	host, port, err := splitAuthority(requestHost, t.scheme)
	if err != nil {
		return false
	}
	return sameAuthority(host, port, t.host, t.port)
}

// sameAuthority is the one comparison initiation and the provider return
// both decide by: two parsed authorities name the same host and port.
func sameAuthority(hostA, portA, hostB, portB string) bool {
	return hostA == hostB && portA == portB
}

func (t CallbackTarget) valid() bool { return t.callbackURL != "" }

// NewBrowserCallback validates the browser's Origin against the
// request's own Host and returns the callback that page can complete.
// The page must be the origin it claims and must use HTTPS unless it
// is a loopback site; the provider callback is never derived from a
// forwarded header.
func NewBrowserCallback(origin, requestHost string) (CallbackTarget, error) {
	scheme, host, port, err := parseOrigin(origin)
	if err != nil {
		return CallbackTarget{}, err
	}
	reqHost, reqPort, err := splitAuthority(requestHost, scheme)
	if err != nil {
		return CallbackTarget{}, err
	}
	if !sameAuthority(reqHost, reqPort, host, port) {
		return CallbackTarget{}, errors.New("origin does not match the request's own address")
	}
	return newCallbackTarget(scheme, host, port)
}

// ParseCallbackURL rebuilds the binding a stored attempt recorded, so
// the provider's return can be checked against it.
func ParseCallbackURL(raw string) (CallbackTarget, error) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return CallbackTarget{}, errors.New("callback must be a nonempty url")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return CallbackTarget{}, err
	}
	scheme := u.Scheme // url.Parse lowercases the scheme
	if scheme != "http" && scheme != "https" {
		return CallbackTarget{}, errors.New("callback must be an http(s) url")
	}
	if u.Opaque != "" || u.User != nil {
		return CallbackTarget{}, errors.New("callback must not carry credentials")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		return CallbackTarget{}, errors.New("callback must not carry a query or fragment")
	}
	if u.EscapedPath() != CallbackPath {
		return CallbackTarget{}, errors.New("callback must be the sign-in return route")
	}
	if u.Host == "" {
		return CallbackTarget{}, errors.New("callback must name a host")
	}
	host, port, err := splitAuthority(u.Host, scheme)
	if err != nil {
		return CallbackTarget{}, err
	}
	return newCallbackTarget(scheme, host, port)
}

// newCallbackTarget builds the one accepted shape from parsed parts.
func newCallbackTarget(scheme, host, port string) (CallbackTarget, error) {
	loopback := isLoopbackHost(host)
	if scheme == "http" && !loopback {
		return CallbackTarget{}, ErrInsecureOrigin
	}
	applicationType := "web"
	if loopback {
		applicationType = "native"
	}
	return CallbackTarget{
		callbackURL:     scheme + "://" + joinAuthority(host, port) + CallbackPath,
		applicationType: applicationType,
		scheme:          scheme,
		host:            host,
		port:            port,
	}, nil
}

// parseOrigin splits a serialized browser origin: exactly
// scheme://host[:port], with no path, query, fragment or credentials.
func parseOrigin(raw string) (scheme, host, port string, err error) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return "", "", "", errors.New("origin must be a nonempty serialized origin")
	}
	if strings.ContainsAny(raw, "?#") {
		return "", "", "", errors.New("origin must not carry a path, query or fragment")
	}
	for _, r := range raw {
		if r <= 0x20 || r == 0x7f {
			return "", "", "", errors.New("origin contains whitespace or control characters")
		}
	}
	u, parsed := url.Parse(raw)
	if parsed != nil {
		return "", "", "", parsed
	}
	scheme = u.Scheme // url.Parse lowercases the scheme
	if scheme != "http" && scheme != "https" {
		return "", "", "", errors.New("origin must be an http(s) origin")
	}
	if u.Opaque != "" || u.User != nil || u.Path != "" {
		return "", "", "", errors.New("origin must be a bare scheme://host[:port]")
	}
	if u.Host == "" {
		return "", "", "", errors.New("origin must name a host")
	}
	host, port, err = splitAuthority(u.Host, scheme)
	return scheme, host, port, err
}

// splitAuthority strictly parses host[:port]: an optional bracketed
// IPv6 literal, an optional numeric port, nothing else. The port is
// elided when it is the scheme's default.
func splitAuthority(authority, scheme string) (host, port string, err error) {
	if authority == "" {
		return "", "", errors.New("authority must not be empty")
	}
	if strings.ContainsAny(authority, "/?#@\\,") {
		return "", "", errors.New("authority contains an invalid character")
	}
	for _, r := range authority {
		if r <= 0x20 || r >= 0x7f {
			return "", "", errors.New("authority must be printable ascii")
		}
	}
	var portText string
	hasPort := false
	if strings.HasPrefix(authority, "[") {
		end := strings.IndexByte(authority, ']')
		if end < 0 {
			return "", "", errors.New("authority has an unbalanced bracket")
		}
		host = authority[1:end]
		rest := authority[end+1:]
		switch {
		case rest == "":
		case strings.HasPrefix(rest, ":"):
			hasPort = true
			portText = rest[1:]
		default:
			return "", "", errors.New("authority has trailing data after the bracket")
		}
		if !strings.Contains(host, ":") || net.ParseIP(host) == nil {
			return "", "", errors.New("bracketed authority must be an ipv6 literal")
		}
	} else if i := strings.IndexByte(authority, ':'); i >= 0 {
		if strings.Contains(authority[i+1:], ":") {
			return "", "", errors.New("ipv6 literals must be bracketed")
		}
		host, hasPort, portText = authority[:i], true, authority[i+1:]
	} else {
		host = authority
	}
	host = strings.ToLower(host)
	if !validHostName(host) {
		return "", "", errors.New("authority has an invalid host")
	}
	if !hasPort {
		return host, "", nil
	}
	if portText == "" {
		return "", "", errors.New("authority has an empty port")
	}
	if portText[0] == '0' {
		// 08080 is not a second spelling of 8080: the browser never
		// serializes a port that way, and accepting it would invent an
		// equivalence between authorities.
		return "", "", errors.New("port must not have a leading zero")
	}
	for _, r := range portText {
		if r < '0' || r > '9' {
			return "", "", errors.New("port must be numeric")
		}
	}
	n, err := strconv.Atoi(portText)
	if err != nil || n < 1 || n > 65535 {
		return "", "", errors.New("port must be between 1 and 65535")
	}
	if n == defaultPort(scheme) {
		return host, "", nil
	}
	return host, strconv.Itoa(n), nil
}

// validHostName accepts an IP literal or an ASCII DNS-style name. The
// browser serializes internationalized names to ASCII; anything else
// is rejected rather than guessed into an equivalence.
func validHostName(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	if net.ParseIP(host) != nil {
		return true
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range label {
			c := label[i]
			if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
				continue
			}
			return false
		}
	}
	return true
}

// isLoopbackHost reports the one class of site allowed plain HTTP.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// joinAuthority renders host[:port], bracketing an IPv6 host.
func joinAuthority(host, port string) string {
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port == "" {
		return host
	}
	return host + ":" + port
}

// defaultPort is the port a scheme's authority leaves unwritten.
func defaultPort(scheme string) int {
	if scheme == "https" {
		return 443
	}
	return 80
}
