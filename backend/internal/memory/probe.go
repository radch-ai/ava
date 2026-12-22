package memory

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	hindsight "github.com/vectorize-io/hindsight/hindsight-clients/go"

	"github.com/radch-ai/ava/backend/internal/security"
)

// compatibleAPIMajor is the Hindsight HTTP API major this build speaks.
// A server on another major is not "connected": the retain/recall
// contract this plugin later depends on is not guaranteed.
const compatibleAPIMajor = 1

// probeHTTPClient is shared by every probe. It bounds connection,
// header, and total time; the SDK's default client has no timeout.
var probeHTTPClient = &http.Client{
	Timeout: ProbeTimeout,
	Transport: &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		IdleConnTimeout:       30 * time.Second,
		MaxIdleConns:          4,
	},
	// Credentials must not follow a redirect to another origin, nor a
	// downgrade to plain HTTP that would expose them on the way.
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) == 0 {
			return nil
		}
		first := via[0].URL
		if !strings.EqualFold(req.URL.Host, first.Host) ||
			(first.Scheme == "https" && req.URL.Scheme != "https") {
			return errors.New("refusing cross-origin redirect")
		}
		return nil
	},
}

// NewHindsightClient builds an SDK client bound to baseURL with the
// saved key. Every conversation-memory call shares the probe's bounded
// HTTP client and its cross-origin redirect guard, so credentials
// behave the same on every path.
func NewHindsightClient(baseURL, apiKey string) *hindsight.APIClient {
	cfg := hindsight.NewConfiguration()
	cfg.Servers = hindsight.ServerConfigurations{{URL: baseURL}}
	cfg.HTTPClient = probeHTTPClient
	if apiKey != "" {
		cfg.AddDefaultHeader("Authorization", "Bearer "+apiKey)
	}
	return hindsight.NewAPIClient(cfg)
}

// probeHindsight authenticates, reads the API version, and exercises a
// protected non-mutating call. Public /health alone proves neither
// credentials nor database readiness.
func probeHindsight(ctx context.Context, baseURL, apiKey string) (string, error) {
	client := NewHindsightClient(baseURL, apiKey)

	version, _, err := client.MonitoringAPI.GetVersion(ctx).Execute()
	if err != nil {
		return "", probeError(err, apiKey)
	}
	if version == nil || version.ApiVersion == "" {
		return "", errors.New("the Hindsight service did not report an API version")
	}
	if err := checkAPIVersion(version.ApiVersion); err != nil {
		return "", err
	}

	// Banks listing is read-only and authenticated: it proves the key
	// works and the database answers. The SDK's generated Execute
	// drains and closes every response body on both success and error.

	if _, _, err := client.BanksAPI.ListBanks(ctx).Execute(); err != nil {
		return "", probeError(err, apiKey)
	}
	return version.ApiVersion, nil
}

// checkAPIVersion accepts the compatible major and rejects everything
// else rather than discovering it mid-retain later.
func checkAPIVersion(raw string) error {
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(raw), "v"), ".")
	major, err := parseUint(parts[0])
	if err != nil || major != compatibleAPIMajor {
		return fmt.Errorf("the Hindsight API %s is not compatible — ava needs %d.x", raw, compatibleAPIMajor)
	}
	return nil
}

// probeError turns an SDK error into a bounded, scrubbed sentence.
// A Hindsight 401 stays a connection failure: only ava's own auth
// middleware may answer a session 401. The SDK sets its error text to
// the HTTP status line on non-2xx replies, so exact matching on those
// constants classifies the response — a substring "401" anywhere in a
// URL or body would misclassify unrelated failures.
func probeError(err error, apiKey string) error {
	// The SDK returns *GenericOpenAPIError; matching the value type
	// never classifies and leaks the raw status line instead.
	var apiErr *hindsight.GenericOpenAPIError
	if errors.As(err, &apiErr) {
		switch strings.TrimSpace(apiErr.Error()) {
		case "401 Unauthorized", "403 Forbidden":
			return errors.New("the Hindsight service rejected the API key")
		}
	}
	// The probe's own client deadline is a connection failure; a
	// cancelled parent is classified by its caller from ctx.Err().
	if errors.Is(err, context.DeadlineExceeded) || isTimeoutError(err) {
		return errors.New("the Hindsight service did not answer before the connection deadline")
	}
	// Scrub the live credential before clipping: a key that straddles
	// the cut would otherwise survive as a prefix.
	msg := scrubCredential(err, apiKey).Error()
	scrubber := security.NewPatternScrubber()
	clean, _ := scrubber.ScrubString(msg)
	clean = strings.TrimSpace(clean)
	if clean == "" {
		clean = "connection failed"
	}
	// Response bodies are useful for a diagnosis but not the whole
	// transcript of a misbehaving server.
	return errors.New(clip(clean, 240))
}

// isTimeoutError recognizes the HTTP client's own deadline without
// matching message text.
func isTimeoutError(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// scrubCredential removes a live credential from an error the UI will
// render verbatim: a server that echoes the Authorization value back
// into a body must not turn the probe into a key disclosure. The key
// and the managed child's token both pass through here.
func scrubCredential(err error, secret string) error {
	if secret == "" || !strings.Contains(err.Error(), secret) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), secret, "…"))
}
