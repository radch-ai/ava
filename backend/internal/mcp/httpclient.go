package mcp

// Hardened HTTP transport: the host, not the model or the server, owns
// egress, plaintext-credential policy and the decoded response ceiling.
// Everything mcp-go would otherwise decide is decided here: no proxy, no
// redirects, no independent DNS re-resolution, no unbounded body.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/internal/security"
)

// Destination policy errors are re-exported so callers (the API's 400
// mapping, diagnostics codes) can name a denial class without importing
// the primitives package.
var (
	// ErrDestinationDenied is the non-public-destination denial: a
	// loopback or LAN endpoint without its approved exception.
	ErrDestinationDenied = security.ErrPrivateDenied
	// ErrLinkLocalDenied is the always-denied link-local/metadata class.
	ErrLinkLocalDenied = security.ErrLinkLocalDenied
	// ErrUnresolvedHost is a name that produced no address to validate.
	ErrUnresolvedHost = security.ErrUnresolved
)

var (
	// ErrInsecureCredentials denies credential injection over plaintext
	// HTTP to a destination that is not an approved loopback/LAN
	// endpoint.
	ErrInsecureCredentials = errors.New(
		"insecure transport denied: plaintext HTTP with credentials requires an approved loopback/LAN endpoint")
	// ErrResponseTooLarge aborts a response that passes the decoded-byte
	// ceiling; the partial buffer is never surfaced.
	ErrResponseTooLarge = fmt.Errorf("response too large: over %d bytes", MaxResponseBytes)
)

// guardedDial resolves, classifies, validates and then dials the address
// it validated — the same pass runs at connect time, so a DNS answer
// cannot drift between policy check and TCP connect.
func guardedDial(cfg ServerConfig) func(ctx context.Context, network, addr string) (net.Conn, error) {
	plaintextCreds := endpointPlaintext(cfg) && (len(cfg.Headers) > 0 || cfg.Tokens != nil)
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("dial %q: %w", addr, err)
		}
		// One budget covers resolution and the dial loop: a slow DNS
		// answer cannot restart the clock.
		dialCtx, cancel := context.WithTimeout(ctx, ConnectTimeout)
		defer cancel()
		addrs, classes, err := security.ResolveClass(dialCtx, host)
		if err != nil {
			return nil, err
		}
		if err := security.DestinationAllowed(classes, cfg.AllowPrivateNetwork); err != nil {
			return nil, err
		}
		if plaintextCreds {
			for _, class := range classes {
				if class != security.ClassLoopback && class != security.ClassPrivate {
					return nil, ErrInsecureCredentials
				}
			}
		}
		dialer := &net.Dialer{}
		var lastErr error
		for _, ip := range addrs {
			conn, dialErr := dialer.DialContext(dialCtx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, fmt.Errorf("dial %s: %w", host, lastErr)
	}
}

// newHTTPClient builds the hardened client every MCP request rides: no
// proxy, a pinning dial, a bounded body, and no redirects. The
// scrubber is the connection's own — no per-request construction.
func newHTTPClient(cfg ServerConfig, scrub *security.Scrubber) *http.Client {
	rt := &http.Transport{
		// A proxy re-resolves the destination: that would defeat the
		// address pinning below.
		Proxy: nil,
		// Resolution, classification and dial happen in one pass.
		DialContext:         guardedDial(cfg),
		TLSHandshakeTimeout: ConnectTimeout,
		ForceAttemptHTTP2:   true,
		// Keep-alive reuse for the concurrent-call pattern: 16 covers
		// any per-server admission budget (DefaultLimits) with headroom
		// for the global one, and idle conns close after 90s.
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
	}
	client := &http.Client{
		Transport: &limitRT{
			rt:             rt,
			allowPlaintext: cfg.AllowPlaintext,
			hasCreds:       len(cfg.Headers) > 0,
			plaintext:      endpointPlaintext(cfg),
			scrub:          scrub,
		},
		// Redirects are denied outright: an approved endpoint's
		// authority cannot be widened by a 3x, and credentials are
		// never forwarded to another host.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		// The whole-call deadline belongs to the invocation context,
		// not to the HTTP client.
		Timeout: 0,
	}
	if cfg.Tokens != nil {
		// The token layer sits outermost: the policy below it then
		// sees the Authorization header it injects and holds the
		// connection to the plaintext-credential rules. The bound
		// resource is parsed once, not per request.
		bound, err := url.Parse(cfg.URL)
		if err != nil {
			// A URL the parser refuses carries no resource to bind to:
			// the token layer then refuses every request (fail closed).
			bound = nil
		}
		client.Transport = &tokenRT{src: cfg.Tokens, base: client.Transport, bound: bound}
	}
	return client
}

// DiscoveryClient builds the hardened client a pre-install catalog probe
// rides: the same pinning dial, bounded body and no-redirect policy as a
// live connection, with no credentials to disclose. Private destinations
// stay denied, so a catalog-supplied URL can never become an SSRF hop.
func DiscoveryClient(endpoint string) *http.Client {
	return newHTTPClient(
		ServerConfig{Transport: TransportHTTP, URL: endpoint},
		security.NewScrubber(nil),
	)
}

// OAuthClient builds the hardened client one OAuth protocol request
// rides — metadata, registration, code exchange or refresh. Policy is
// classified against destination, the URL actually requested, never
// against the MCP endpoint the grant is for: HTTPS is required, private
// destinations are denied unless approved, bodies stay bounded. The
// client carries no credentials of its own.
func OAuthClient(destination string, allowPrivateNetwork bool) (*http.Client, error) {
	u, err := url.Parse(destination)
	if err != nil || u.Host == "" || u.Scheme != "https" {
		return nil, errors.New("oauth endpoints must be https urls")
	}
	return newHTTPClient(ServerConfig{
		Transport:           TransportHTTP,
		URL:                 destination,
		AllowPrivateNetwork: allowPrivateNetwork,
	}, security.NewPatternScrubber()), nil
}

// errTokenDestination: the managed token is bound to one MCP resource.
var errTokenDestination = errors.New(
	"managed access token refused: the request is not for the bound MCP resource")

// tokenRT mints the Authorization header per request from a
// TokenSource. The header goes to the bound MCP resource only; a token
// failure is an ordinary transport error and nothing is dispatched.
type tokenRT struct {
	src   TokenSource
	base  http.RoundTripper
	bound *url.URL
}

// RoundTrip obtains a token and sends a clone of the request with the
// Bearer header set.
func (t *tokenRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if !sameResourceURL(req.URL, t.bound) {
		return nil, errTokenDestination
	}
	token, err := t.src.Token(req.Context())
	if err != nil {
		return nil, fmt.Errorf("access token: %w", err)
	}
	if token == "" {
		return nil, errors.New("access token: the source returned no token")
	}
	out := req.Clone(req.Context())
	out.Header.Set("Authorization", "Bearer "+token)
	return t.base.RoundTrip(out)
}

// sameResourceURL reports whether the request targets exactly the
// bound resource: scheme and host compared case-insensitively, path and
// query exactly — the same identity discovery validates a resource
// against, so a token follows one resource, not one path prefix.
func sameResourceURL(req *url.URL, bound *url.URL) bool {
	if bound == nil {
		return false
	}
	return strings.EqualFold(req.Scheme, bound.Scheme) &&
		strings.EqualFold(req.Host, bound.Host) &&
		req.EscapedPath() == bound.EscapedPath() &&
		req.RawQuery == bound.RawQuery &&
		req.ForceQuery == bound.ForceQuery
}

// endpointPlaintext reports whether the configured endpoint is plaintext
// HTTP (as opposed to HTTPS).
func endpointPlaintext(cfg ServerConfig) bool {
	u, err := url.Parse(cfg.URL)
	return err == nil && u.Scheme == "http"
}

// limitRT is the HTTP round tripper every MCP request rides: it denies
// credential-bearing plaintext requests outright and bounds both the
// success body and the error body mcp-go folds into messages.
type limitRT struct {
	rt             *http.Transport
	allowPlaintext bool
	hasCreds       bool
	plaintext      bool
	scrub          *security.Scrubber
}

// RoundTrip applies the transport policy to one request.
func (l *limitRT) RoundTrip(req *http.Request) (*http.Response, error) {
	// The request is the authority on whether credentials ride it —
	// net/http injects Basic auth from URL userinfo before RoundTrip.
	hasCreds := l.hasCreds || req.URL.User != nil || req.Header.Get("Authorization") != ""
	if l.plaintext && hasCreds && !l.allowPlaintext {
		return nil, ErrInsecureCredentials
	}
	resp, err := l.rt.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// mcp-go reads this body into an error string; a bounded,
		// scrubbed copy is all it may see. Success stays raw — a 201
		// registration answer must parse.
		resp.Body = sanitizedErrorBody(resp.Body, l.scrub)
		return resp, nil
	}
	resp.Body = &boundedBody{inner: resp.Body, remaining: MaxResponseBytes}
	return resp, nil
}

// sanitizedErrorBody replaces a non-success body with its bounded,
// sanitized text. Anything over the error-body ceiling becomes a static
// marker: a partial buffer never leaves this function.
func sanitizedErrorBody(body io.ReadCloser, scrub *security.Scrubber) io.ReadCloser {
	defer func() { _ = body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(body, maxErrorBodyBytes+1))
	if err != nil || len(raw) > maxErrorBodyBytes {
		return io.NopCloser(strings.NewReader("[response body withheld: over the error-body limit]"))
	}
	text, _ := scrub.ScrubString(string(raw))
	return io.NopCloser(strings.NewReader(text))
}

// boundedBody fails the read that would cross the decoded-byte ceiling,
// so accumulation stops incrementally instead of after the fact.
type boundedBody struct {
	inner     io.ReadCloser
	remaining int64
	over      bool
}

// Read passes through until the ceiling, then refuses. A body of exactly
// the ceiling is a clean end, not an overflow: reaching zero is
// settled by a one-byte probe rather than by remembering the reader said
// nil.
func (b *boundedBody) Read(p []byte) (int, error) {
	if b.over {
		return 0, ErrResponseTooLarge
	}
	if b.remaining <= 0 {
		var probe [1]byte
		n, err := b.inner.Read(probe[:])
		if n > 0 {
			b.over = true
			return 0, ErrResponseTooLarge
		}
		if errors.Is(err, io.EOF) {
			return 0, io.EOF
		}
		if err == nil && n == 0 {
			// A reader that never yields bytes nor errors must not pin
			// the consumer in a spin.
			return 0, io.ErrNoProgress
		}
		return 0, err
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.inner.Read(p)
	b.remaining -= int64(n)
	if b.remaining <= 0 && err == nil {
		// The next read settles end-of-stream versus overflow.
		return n, nil
	}
	return n, err
}

// Close closes the underlying body.
func (b *boundedBody) Close() error { return b.inner.Close() }

// scrubLogger sanitizes everything mcp-go logs: its SSE reader logs raw
// event data on a decode failure, which must never reach a log sink
// unsanitized.
type scrubLogger struct {
	scrub *security.Scrubber
	log   zerolog.Logger
}

// transportLog is the MCP protocol logger: stderr, component-tagged,
// gated by the global zerolog level so AVA_*_LOG_LEVEL filters it like
// everything else. The dial chain carries no injectable logger, and
// SetGlobalLevel applies to every zerolog logger alike.
var transportLog = zerolog.New(os.Stderr).With().Timestamp().Str("component", "mcp-transport").Logger()

// Infof logs one scrubbed informational line.
func (l scrubLogger) Infof(format string, v ...any) { l.write(false, format, v...) }

// Errorf logs one scrubbed error line.
func (l scrubLogger) Errorf(format string, v ...any) { l.write(true, format, v...) }

// write formats, scrubs, then logs — the order that keeps a value from
// ever being observable. The protocol level maps onto the zerolog level
// itself: mcp-go's errors are the lines an operator needs to see.
func (l scrubLogger) write(errLevel bool, format string, v ...any) {
	line := fmt.Sprintf(format, v...)
	if l.scrub != nil {
		line, _ = l.scrub.ScrubString(line)
	}
	event := l.log.Info()
	if errLevel {
		event = l.log.Error()
	}
	event.Msg(line)
}

// ProbeClient is DiscoveryClient for an endpoint the operator already
// approved: a catalog probe and a pending sign-in ride it to reach the
// MCP server's own authorization metadata. No credentials ride it, and
// the approvals reach the probed endpoint's origin only: a challenge may
// name any metadata URL, and whatever lies outside that origin is held
// to the default public-HTTPS policy.
func ProbeClient(endpoint string, allowPrivateNetwork, allowPlaintext bool) *http.Client {
	cfg := ServerConfig{Transport: TransportHTTP, URL: endpoint}
	cfg.AllowPrivateNetwork, cfg.AllowPlaintext = allowPrivateNetwork, allowPlaintext
	if !allowPrivateNetwork && !allowPlaintext {
		return newHTTPClient(cfg, security.NewPatternScrubber())
	}
	approved := newHTTPClient(cfg, security.NewPatternScrubber())
	cfg.AllowPrivateNetwork, cfg.AllowPlaintext = false, false
	return &http.Client{
		Transport: approvalScope{
			origin:   originOf(endpoint),
			approved: approved.Transport,
			deflt:    newHTTPClient(cfg, security.NewPatternScrubber()).Transport,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       0,
	}
}

// approvalScope routes each request to the transport its destination
// earned: the approved one for the probed endpoint's own origin, the
// default policy everywhere else.
type approvalScope struct {
	origin   string
	approved http.RoundTripper
	deflt    http.RoundTripper
}

// RoundTrip picks the policy by request origin.
func (s approvalScope) RoundTrip(req *http.Request) (*http.Response, error) {
	if originOf(req.URL.String()) == s.origin {
		return s.approved.RoundTrip(req)
	}
	return s.deflt.RoundTrip(req)
}

// originOf is a URL's scheme://host origin, lowercased and with the
// scheme's default port elided; "" when unparsable.
func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	return scheme + "://" + host
}
