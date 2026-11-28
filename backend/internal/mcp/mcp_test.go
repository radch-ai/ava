package mcp

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	mcpsdk "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/radch-ai/ava/backend/internal/mcptest"
	"github.com/radch-ai/ava/backend/internal/security"
)

// newInProcess starts a client over mcp-go's in-process transport — real
// MCP handshake and dispatch, no sockets. Transport-hardening behavior is
// covered over real HTTP (http_test.go); this fixture pins the client's
// own wrapping rules fast.
func newInProcess(t *testing.T, slug string, timeout time.Duration, extra ...mcpsdk.Tool) *Client {
	t.Helper()
	s := mcpserver.NewMCPServer("ava-test-helper", "1.0.0")
	s.AddTool(mcptest.EchoTool(), mcptest.EchoHandler)
	for _, tl := range extra {
		s.AddTool(tl, mcptest.EchoHandler)
	}
	c, err := newClient(context.Background(), ServerConfig{
		ID:      slug,
		URL:     "http://in-process.test/mcp",
		Timeout: timeout,
	}, transport.NewInProcessTransport(s), nil, security.NewScrubber(nil))
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// syncOnce runs one discovery pass and returns the listing.
func syncOnce(t *testing.T, c *Client) []ListedTool {
	t.Helper()
	listed, err := c.SyncStaged(context.Background())
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	c.Commit()
	return listed
}

func TestInProcessRoundTrip(t *testing.T) {
	c := newInProcess(t, "helper", 5*time.Second)

	syncOnce(t, c)
	inv, ok := c.InvokableByRemote("echo")
	if !ok {
		t.Fatal("echo not cached after sync")
	}

	out, err := inv.InvokableRun(context.Background(), `{"text":"hello mcp"}`)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	// A single text block is delivered as text, not wrapped in a
	// CallToolResult envelope.
	if out != "hello mcp" {
		t.Fatalf("result = %q, want the bare text", out)
	}
}

// The native text path is what the admission chain bounds — one text
// block never arrives JSON-enveloped.
func TestTextResultNotJsonEnveloped(t *testing.T) {
	c := newInProcess(t, "helper", 5*time.Second)
	syncOnce(t, c)
	inv, ok := c.InvokableByRemote("echo")
	if !ok {
		t.Fatal("echo not cached after sync")
	}
	out, err := inv.InvokableRun(context.Background(), `{"text":"plain answer"}`)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if strings.HasPrefix(out, `{"content":`) || strings.Contains(out, `"type":"text"`) {
		t.Fatalf("result is still a JSON envelope: %q", out)
	}
	if out != "plain answer" {
		t.Fatalf("result = %q, want the text verbatim", out)
	}
}

func TestSyncCachesForPerTurnLookup(t *testing.T) {
	c := newInProcess(t, "helper", 5*time.Second)

	listed := syncOnce(t, c)
	if len(listed) != 1 || listed[0].Remote != "echo" {
		t.Fatalf("listing = %+v, want one echo tool", listed)
	}
	if listed[0].Description == "" {
		t.Fatal("listing carries no description")
	}
	if !strings.Contains(listed[0].DefinitionJSON, `"inputSchema"`) {
		t.Fatalf("definition = %s, want the advertised schema", listed[0].DefinitionJSON)
	}

	inv, ok := c.InvokableByRemote("echo")
	if !ok {
		t.Fatal("echo not cached after sync")
	}
	out, err := inv.InvokableRun(context.Background(), `{"text":"cached"}`)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out != "cached" {
		t.Fatalf("result = %q, want the bare text", out)
	}

	if _, ok := c.InvokableByRemote("missing"); ok {
		t.Fatal("uncached remote resolved")
	}
}

func TestSyncKeepsRemoteNamesAndCallsEveryTool(t *testing.T) {
	names := []string{
		"echo",
		"notes.search/v2",
		"搜索",
		strings.Repeat("x", 90),
		strings.Repeat("x", 90) + "y",
	}
	s := mcpserver.NewMCPServer("ava-test-aliases", "1.0.0")
	for _, name := range names {
		s.AddTool(mcpsdk.NewTool(name),
			func(context.Context, mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
				return mcpsdk.NewToolResultText(name), nil
			})
	}
	c, err := newClient(t.Context(), ServerConfig{
		ID: "helper", URL: "http://in-process.test/mcp", Timeout: 5 * time.Second,
	}, transport.NewInProcessTransport(s), nil, security.NewScrubber(nil))
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	listed := syncOnce(t, c)
	if len(listed) != len(names) {
		t.Fatalf("listing = %+v, want every remote tool", listed)
	}
	valid := regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	advertised := make(map[string]string, len(names))
	for _, name := range names {
		inv, ok := c.InvokableByRemote(name)
		if !ok {
			t.Fatalf("remote tool %q not cached", name)
		}
		info, err := inv.Info(t.Context())
		if err != nil {
			t.Fatalf("info %q: %v", name, err)
		}
		if !valid.MatchString(info.Name) {
			t.Fatalf("provider cannot carry alias %q for %q", info.Name, name)
		}
		if previous, exists := advertised[info.Name]; exists {
			t.Fatalf("alias %q shared by %q and %q", info.Name, previous, name)
		}
		advertised[info.Name] = name
		out, err := inv.InvokableRun(t.Context(), `{}`)
		if err != nil || out != name {
			t.Fatalf("call %q = %q, %v; want original remote tool", name, out, err)
		}
	}
}

func TestUnnamedToolRejectsCatalog(t *testing.T) {
	c := &Client{scrub: security.NewPatternScrubber()}
	_, err := c.buildListing([]rawTool{{}})
	var catalog *CatalogError
	if !errors.As(err, &catalog) || catalog.Code != CodeCatalogInvalidSchema {
		t.Fatalf("unnamed tool error = %v, want catalog rejection", err)
	}
}

func TestNameHelpers(t *testing.T) {
	if got := CatalogID("gh", "search_issues"); got != "gh:search_issues" {
		t.Fatalf("CatalogID = %q", got)
	}
}

func TestModelNamesDisambiguateRemoteIdentities(t *testing.T) {
	identities := [][2]string{
		{"a", "b_c"},
		{"a_b", "c"},
		{"a", "search"},
		{"b", "search"},
		{"a", "notes.search"},
		{"a", "notes_search"},
		{"a", strings.Repeat("x", 100)},
		{"a", strings.Repeat("x", 100) + "y"},
	}
	seen := make(map[string][2]string, len(identities))
	for _, identity := range identities {
		name := ModelName(identity[0], identity[1])
		if previous, exists := seen[name]; exists {
			t.Fatalf("alias %q shared by %q and %q", name, previous, identity)
		}
		seen[name] = identity
	}
}

func TestServerConfigValidate(t *testing.T) {
	cases := []struct {
		name string
		cfg  ServerConfig
		ok   bool
	}{
		{"http ok", ServerConfig{Transport: TransportHTTP, URL: "http://x"}, true},
		{"http no url", ServerConfig{Transport: TransportHTTP}, false},
		{"http no host", ServerConfig{Transport: TransportHTTP, URL: "http://"}, false},
		{"http userinfo", ServerConfig{Transport: TransportHTTP, URL: "http://u:p@x/mcp"}, false},
		{"http non-http scheme", ServerConfig{Transport: TransportHTTP, URL: "ftp://x/mcp"}, false},
		{"stdio ok", ServerConfig{Transport: TransportStdio, Command: "/bin/true"}, true},
		{"stdio no command", ServerConfig{Transport: TransportStdio}, false},
		{"stdio blank command", ServerConfig{Transport: TransportStdio, Command: "  "}, false},
		{"stdio with url", ServerConfig{Transport: TransportStdio, Command: "/bin/true", URL: "http://x"}, false},
		{"unknown transport", ServerConfig{Transport: "sse", URL: "http://x"}, false},
		{"absent transport", ServerConfig{URL: "http://x"}, false},
	}
	for _, tc := range cases {
		err := tc.cfg.validate()
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}

func TestSameConfig(t *testing.T) {
	base := ServerConfig{
		ID: "s", Transport: TransportHTTP, URL: "http://x/mcp",
		Headers: map[string]string{"A": "1", "B": "2"},
	}

	same := base
	same.Headers = map[string]string{"B": "2", "A": "1"} // map order is irrelevant
	same.Timeout = DefaultTimeout                        // effective timeout is the same
	if !sameConfig(base, same) {
		t.Fatal("equivalent configs compare unequal")
	}

	changed := base
	changed.URL = "http://y/mcp"
	if sameConfig(base, changed) {
		t.Fatal("different url compares equal")
	}

	changed = base
	changed.Headers = map[string]string{"A": "1"}
	if sameConfig(base, changed) {
		t.Fatal("different headers compare equal")
	}

	// Policy approvals are part of a connection's identity: widening one
	// must redial, never silently reuse a client that skipped the check.
	changed = base
	changed.AllowPrivateNetwork = true
	if sameConfig(base, changed) {
		t.Fatal("changed destination approval compares equal")
	}
	changed = base
	changed.AllowPlaintext = true
	if sameConfig(base, changed) {
		t.Fatal("changed plaintext approval compares equal")
	}

	// A stdio connection's identity is the process shape: transport,
	// command, args, env values and the inherit switch.
	stdio := ServerConfig{
		ID: "s", Transport: TransportStdio, Command: "/bin/true",
		Args: []string{"a"}, Env: map[string]string{"K": "v"},
	}
	sameStdio := stdio
	sameStdio.Args = []string{"a"}
	sameStdio.Env = map[string]string{"K": "v"}
	if !sameConfig(stdio, sameStdio) {
		t.Fatal("equivalent stdio configs compare unequal")
	}
	for _, mut := range []func(*ServerConfig){
		func(c *ServerConfig) { c.Transport = TransportHTTP },
		func(c *ServerConfig) { c.Command = "/bin/false" },
		func(c *ServerConfig) { c.Args = []string{"b"} },
		func(c *ServerConfig) { c.Env = map[string]string{"K": "other"} },
		func(c *ServerConfig) { c.InheritEnv = true },
	} {
		changed := stdio
		mut(&changed)
		if sameConfig(stdio, changed) {
			t.Fatal("changed stdio connection field compares equal")
		}
	}
}

// A replaced connection is retired, not aborted: a call already on the
// old wire finishes there, and only then is the old client torn down.
func TestAdoptRetiresInsteadOfAborting(t *testing.T) {
	m := NewManager()
	t.Cleanup(m.CloseAll)
	cfg := ServerConfig{ID: "helper", URL: "http://in-process.test/mcp", Timeout: 5 * time.Second}
	first := newInProcess(t, "helper", 5*time.Second)
	m.Adopt(cfg, first)
	syncOnce(t, first)
	inv, ok := first.InvokableByRemote("echo")
	if !ok {
		t.Fatal("echo not cached after sync")
	}

	// The call takes its slot on the live client, then the refresh
	// replaces that client.
	held := make(chan string, 1)
	go func() {
		out, err := inv.InvokableRun(context.Background(), `{"text":"held"}`)
		if err != nil {
			held <- "error: " + err.Error()
			return
		}
		held <- out
	}()
	// The borrow happens inside InvokableRun; wait for it before swapping.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		first.callsMu.Lock()
		n := first.calls
		first.callsMu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	// A changed config is what forces the swap: an equivalent one wins in
	// Adopt and leaves the caller's client closed instead.
	replacement := newInProcess(t, "helper", 5*time.Second)
	m.Adopt(ServerConfig{ID: "helper", URL: "http://in-process.test/mcp/v2", Timeout: 5 * time.Second}, replacement)

	if got := <-held; got != "held" {
		t.Fatalf("call through the retired client = %q, want it to complete", got)
	}
	// Retirement closes the connection once the drain returns.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		first.callsMu.Lock()
		closed := first.closed
		first.callsMu.Unlock()
		if closed {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("retired client was never closed after its call drained")
}

// KnownSecrets covers the header values and their scheme-prefixed token
// forms — what a reflected credential actually looks like.
func TestKnownSecrets(t *testing.T) {
	cfg := ServerConfig{Headers: map[string]string{
		"Authorization": "Bearer tok-123",
		"X-Api-Key":     "key-456",
	}}
	got := cfg.KnownSecrets()
	for _, want := range []string{"Bearer tok-123", "tok-123", "key-456"} {
		if !slices.Contains(got, want) {
			t.Errorf("KnownSecrets() = %v, missing %q", got, want)
		}
	}
}

func TestManagerUnknownIds(t *testing.T) {
	m := NewManager()
	if _, ok := m.Get("missing"); ok {
		t.Fatal("Get on empty manager found a client")
	}
	m.Close("missing") // must not panic
	m.CloseAll()
	m.CloseAll() // idempotent
}

// Lock scope: tearing one client down never blocks another server's
// lookup, and a concurrent Get/Close is race-free.
func TestConcurrentGetDuringClose(t *testing.T) {
	m := NewManager()
	t.Cleanup(m.CloseAll)
	first := newInProcess(t, "first", 5*time.Second)
	second := newInProcess(t, "second", 5*time.Second)
	m.Adopt(ServerConfig{ID: "first", URL: "http://in-process.test/mcp"}, first)
	m.Adopt(ServerConfig{ID: "second", URL: "http://in-process.test/mcp"}, second)

	var (
		wg     sync.WaitGroup
		closed atomic.Bool
		gets   atomic.Int64
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		m.Close("first")
		closed.Store(true)
	}()
	go func() {
		defer wg.Done()
		for !closed.Load() || gets.Load() < 100 {
			if _, ok := m.Get("second"); ok {
				gets.Add(1)
				continue
			}
			// The unrelated server is never dropped by the other's close.
			t.Errorf("unrelated client vanished")
			return
		}
	}()
	wg.Wait()
	if _, ok := m.Get("first"); ok {
		t.Fatal("closed client still cached")
	}
}

// refuseBorrows seals the drain race: after it returns, borrow refuses
// even with zero in-flight calls, so waitDrained then sees every
// dispatch that can ever exist.
func TestRefuseBorrowsBlocksNewDispatches(t *testing.T) {
	c := newInProcess(t, "helper", 5*time.Second)
	if err := c.borrow(); err != nil {
		t.Fatalf("borrow on live client: %v", err)
	}
	c.release()
	c.refuseBorrows()
	if err := c.borrow(); !errors.Is(err, errClientClosed) {
		t.Fatalf("borrow after refuseBorrows = %v, want errClientClosed", err)
	}
}

// A failed listing pass drops the previous pass's staging: StagedListing
// never reports a generation this pass did not validate.
func TestFailedSyncClearsStaleStaging(t *testing.T) {
	srv := mcptest.Start(t)
	c, err := Dial(context.Background(), ServerConfig{
		ID: "helper", Transport: TransportHTTP, URL: srv.URL, Timeout: 5 * time.Second,
		AllowPrivateNetwork: true, AllowPlaintext: true,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.SyncStaged(context.Background()); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if _, ok := c.StagedListing(); !ok {
		t.Fatal("staged listing missing after sync")
	}
	// A restarted server forgets the session: the next listing pass
	// fails on the dead session.
	srv.ExpireSession()
	if _, err := c.SyncStaged(context.Background()); err == nil {
		t.Fatal("sync on a dead session succeeded")
	}
	if _, ok := c.StagedListing(); ok {
		t.Fatal("stale staging survived a failed sync")
	}
}
