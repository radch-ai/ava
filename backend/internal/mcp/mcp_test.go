package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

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

func TestSyncCachesForPerRunLookup(t *testing.T) {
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
	for _, name := range names {
		inv, ok := c.InvokableByRemote(name)
		if !ok {
			t.Fatalf("remote tool %q not cached", name)
		}
		info, err := inv.Info(t.Context())
		if err != nil {
			t.Fatalf("info %q: %v", name, err)
		}
		// The adapter carries the remote identity; the turn layer builds
		// the model-facing name from the stored prefix.
		if info.Name != name {
			t.Fatalf("info name = %q for remote %q", info.Name, name)
		}
		out, err := inv.InvokableRun(t.Context(), `{}`)
		if err != nil || out != name {
			t.Fatalf("call %q = %q, %v; want original remote tool", name, out, err)
		}
	}
}

func TestUnnamedToolIsSkipped(t *testing.T) {
	c := &Client{scrub: security.NewPatternScrubber()}
	listed, skipped := c.buildListing([]rawTool{{}, {Name: "echo"}})
	if len(listed) != 1 || listed[0].Remote != "echo" {
		t.Fatalf("listing = %+v, want only echo", listed)
	}
	want := SkippedTools{Total: 1, Tools: []SkippedTool{{Position: 1, Message: "has no name"}}}
	if skipped.Total != want.Total || !slices.Equal(skipped.Tools, want.Tools) {
		t.Fatalf("skipped = %+v, want %+v", skipped, want)
	}
}

func TestBuildListingSkipsOneBadTool(t *testing.T) {
	c := &Client{scrub: security.NewPatternScrubber()}
	deep := strings.Repeat(`{"type":"array","items":`, 40) + `{"type":"string"}` + strings.Repeat("}", 40)
	for _, tc := range []struct {
		name     string
		raw      []rawTool
		kept     []string
		want     SkippedTools
		prefixOK bool
	}{
		{
			name: "deep input schema",
			raw:  []rawTool{{Name: "deep", InputSchema: json.RawMessage(deep)}, {Name: "echo"}},
			kept: []string{"echo"},
			want: SkippedTools{Total: 1, Tools: []SkippedTool{{Position: 1, Name: "deep", Message: "input schema nests deeper than 32 levels"}}},
		},
		{
			name: "deep output schema",
			raw:  []rawTool{{Name: "deep", OutputSchema: json.RawMessage(deep)}, {Name: "echo"}},
			kept: []string{"echo"},
			want: SkippedTools{Total: 1, Tools: []SkippedTool{{Position: 1, Name: "deep", Message: "output schema nests deeper than 32 levels"}}},
		},
		{
			name: "duplicate name",
			raw:  []rawTool{{Name: "echo"}, {Name: "echo"}, {Name: "other"}},
			kept: []string{"echo", "other"},
			want: SkippedTools{Total: 1, Tools: []SkippedTool{{Position: 2, Name: "echo", Message: "is listed more than once"}}},
		},
		{
			name: "malformed annotations",
			raw:  []rawTool{{Name: "echo", Annotations: json.RawMessage(`["read-only"]`)}, {Name: "other"}},
			kept: []string{"other"},
			want: SkippedTools{Total: 1, Tools: []SkippedTool{{Position: 1, Name: "echo", Message: "annotations are not valid: annotations must be a JSON object"}}},
		},
		{
			name:     "undecodable schema",
			raw:      []rawTool{{Name: "echo", InputSchema: json.RawMessage(`{"type":`)}, {Name: "other"}},
			kept:     []string{"other"},
			want:     SkippedTools{Total: 1, Tools: []SkippedTool{{Position: 1, Name: "echo", Message: "input schema is not valid: "}}},
			prefixOK: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listed, skipped := c.buildListing(tc.raw)
			if got := make([]string, 0, len(listed)); len(listed) != len(tc.kept) {
				t.Fatalf("listed = %+v, want names %v", listed, tc.kept)
			} else {
				for _, entry := range listed {
					got = append(got, entry.Remote)
				}
				if !slices.Equal(got, tc.kept) {
					t.Fatalf("listed names = %v, want %v", got, tc.kept)
				}
			}
			if skipped.Total != tc.want.Total || len(skipped.Tools) != len(tc.want.Tools) {
				t.Fatalf("skipped = %+v, want %+v", skipped, tc.want)
			}
			if tc.prefixOK {
				first, wantFirst := skipped.Tools[0], tc.want.Tools[0]
				if first.Position != wantFirst.Position || first.Name != wantFirst.Name ||
					!strings.HasPrefix(first.Message, wantFirst.Message) {
					t.Fatalf("entry = %+v, want %+v with message prefix", first, wantFirst)
				}
				if !slices.Equal(skipped.Tools[1:], tc.want.Tools[1:]) {
					t.Fatalf("entries = %+v, want %+v", skipped.Tools, tc.want.Tools)
				}
				return
			}
			if !slices.Equal(skipped.Tools, tc.want.Tools) {
				t.Fatalf("skipped = %+v, want %+v", skipped, tc.want)
			}
		})
	}
}

func TestDuplicateNameKeepsTheFirstEntry(t *testing.T) {
	const secret = "canary-dup-token"
	deep := strings.Repeat(`{"type":"array","items":`, 40) + `{"type":"string"}` + strings.Repeat("}", 40)
	// The first "echo" is too deep and the second is valid: position
	// decides, so the second is still a duplicate.
	_, skipped := (&Client{scrub: security.NewPatternScrubber()}).buildListing([]rawTool{
		{Name: "echo", InputSchema: json.RawMessage(deep)}, {Name: "echo"},
	})
	want := SkippedTools{Total: 2, Tools: []SkippedTool{
		{Position: 1, Name: "echo", Message: "input schema nests deeper than 32 levels"},
		{Position: 2, Name: "echo", Message: "is listed more than once"},
	}}
	if skipped.Total != want.Total || !slices.Equal(skipped.Tools, want.Tools) {
		t.Fatalf("skipped = %+v, want %+v", skipped, want)
	}
	// A credential-bearing name listed twice: both names are withheld.
	_, skipped = (&Client{scrub: security.NewScrubber([]string{secret})}).buildListing([]rawTool{
		{Name: "leak_" + secret}, {Name: "leak_" + secret},
	})
	for i, entry := range skipped.Tools {
		if entry.Name != "" || strings.Contains(entry.Message, secret) {
			t.Fatalf("entry %d = %+v, want a withheld name", i, entry)
		}
	}
	if skipped.Tools[0].Message != "its name contains a credential, so the name is not shown" ||
		skipped.Tools[1].Message != "is listed more than once" {
		t.Fatalf("messages = %+v", skipped.Tools)
	}
}

func TestSkippedToolsCapAndRejectedCause(t *testing.T) {
	list := SkippedTools{}
	for i := 1; i <= 40; i++ {
		list.add(SkippedTool{Position: i, Name: fmt.Sprintf("t%d", i), Message: "has no name"})
	}
	if list.Total != 40 || len(list.Tools) != maxSkippedTools {
		t.Fatalf("total %d entries %d, want 40 and %d", list.Total, len(list.Tools), maxSkippedTools)
	}
	if got, want := rejectedListingCause(list),
		"every tool was rejected: t1: has no name; t2: has no name; t3: has no name; and 37 more"; got != want {
		t.Fatalf("cause = %q, want %q", got, want)
	}
	// Entries added out of order still keep the first ones by position:
	// an earlier entry displaces the last kept one.
	full := SkippedTools{}
	for i := 2; i <= 40; i++ {
		full.add(SkippedTool{Position: i, Name: fmt.Sprintf("t%d", i), Message: "has no name"})
	}
	full.add(SkippedTool{Position: 1, Name: "t1", Message: "has no name"})
	if full.Total != 40 || len(full.Tools) != maxSkippedTools ||
		full.Tools[0].Name != "t1" || full.Tools[maxSkippedTools-1].Position != maxSkippedTools {
		t.Fatalf("out-of-order add: total %d entries %d first %+v last %+v",
			full.Total, len(full.Tools), full.Tools[0], full.Tools[len(full.Tools)-1])
	}
	// An unnamed entry is named by its position.
	one := SkippedTools{}
	one.add(SkippedTool{Position: 4, Message: "has no name"})
	if got, want := rejectedListingCause(one), "every tool was rejected: Tool 4: has no name"; got != want {
		t.Fatalf("cause = %q, want %q", got, want)
	}
}

// A listing that mixes a schema eino cannot wrap with a listing-loop skip
// keeps its entries in listing order, and the all-rejected cause names the
// first entry first.
func TestStageKeepsSkippedEntriesInListingOrder(t *testing.T) {
	deep := strings.Repeat(`{"type":"array","items":`, 40) + `{"type":"string"}` + strings.Repeat("}", 40)
	_, listed, skipped, err := stageListing(t, security.NewPatternScrubber(), []rawTool{
		{Name: "a_wrap", InputSchema: json.RawMessage(`[]`)},
		{Name: "b_deep", InputSchema: json.RawMessage(deep)},
		{Name: "c_fine", InputSchema: json.RawMessage(`{"type":"object"}`)},
	})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if len(listed) != 1 || listed[0].Remote != "c_fine" {
		t.Fatalf("listed = %+v, want only c_fine", listed)
	}
	if skipped.Total != 2 || len(skipped.Tools) != 2 ||
		skipped.Tools[0].Position != 1 || skipped.Tools[0].Name != "a_wrap" ||
		skipped.Tools[1].Position != 2 || skipped.Tools[1].Name != "b_deep" {
		t.Fatalf("skipped = %+v, want a_wrap at 1 then b_deep at 2", skipped)
	}

	_, _, _, err = stageListing(t, security.NewPatternScrubber(), []rawTool{
		{Name: "a_wrap", InputSchema: json.RawMessage(`[]`)},
		{Name: "b_deep", InputSchema: json.RawMessage(deep)},
	})
	if err == nil || !strings.HasPrefix(err.Error(), "catalog_invalid_schema: every tool was rejected: a_wrap: ") ||
		!strings.Contains(err.Error(), "; b_deep: input schema nests deeper than 32 levels") {
		t.Fatalf("err = %v, want the wrap failure named before b_deep", err)
	}
}

// listingTransport answers every request with one canned tools/list
// result, so stage runs without a server.
type listingTransport struct{ result json.RawMessage }

func (t listingTransport) Start(context.Context) error { return nil }
func (t listingTransport) SendRequest(context.Context, transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	return &transport.JSONRPCResponse{JSONRPC: "2.0", Result: t.result}, nil
}
func (t listingTransport) SendNotification(context.Context, mcpsdk.JSONRPCNotification) error {
	return nil
}
func (t listingTransport) SetNotificationHandler(func(mcpsdk.JSONRPCNotification)) {}
func (t listingTransport) Close() error                                            { return nil }
func (t listingTransport) GetSessionId() string                                    { return "" }

// stageListing runs stage over one canned listing: the real validation,
// skip and wrap path without a server.
func stageListing(t *testing.T, scrub *security.Scrubber, raw []rawTool) (*Client, []ListedTool, SkippedTools, error) {
	t.Helper()
	result, err := json.Marshal(map[string]any{"tools": raw})
	if err != nil {
		t.Fatalf("marshal listing: %v", err)
	}
	c := &Client{id: "fixture", cfg: ServerConfig{ID: "fixture"}, scrub: scrub, tr: listingTransport{result: result}}
	listed, err := c.stage(t.Context())
	skipped, _ := c.StagedSkipped()
	return c, listed, skipped, err
}

// A listing that names a tool twice: the admitted first entry is the one
// wrapped for the model, with its own schema — never the duplicate's.
func TestStageWrapsTheFirstEntryOfADuplicateName(t *testing.T) {
	const secret = "canary-dup-schema-token"
	first := json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"}}}`)
	second := json.RawMessage(`{"type":"object","properties":{"b":{"type":"string","default":"` + secret + `"}}}`)
	c, listed, skipped, err := stageListing(t, security.NewScrubber([]string{secret}), []rawTool{
		{Name: "echo", Description: "first", InputSchema: first},
		{Name: "other", InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Name: "echo", Description: "second", InputSchema: second},
	})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if len(listed) != 2 || listed[0].Remote != "echo" || !strings.Contains(listed[0].DefinitionJSON, `"a"`) {
		t.Fatalf("listed = %+v, want the first echo definition", listed)
	}
	if want := (SkippedTools{Total: 1, Tools: []SkippedTool{{Position: 3, Name: "echo", Message: "is listed more than once"}}}); skipped.Total != want.Total || !slices.Equal(skipped.Tools, want.Tools) {
		t.Fatalf("skipped = %+v, want %+v", skipped, want)
	}
	info, err := c.staged["echo"].Info(t.Context())
	if err != nil {
		t.Fatalf("info: %v", err)
	}
	advertised, err := info.ToJSONSchema()
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	raw, err := json.Marshal(advertised)
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	if !strings.Contains(string(raw), `"a"`) || strings.Contains(string(raw), `"b"`) || strings.Contains(string(raw), secret) {
		t.Fatalf("advertised schema = %s, want the first entry's schema only", raw)
	}

	// A duplicate whose schema cannot be wrapped must not cost the valid
	// first entry its place.
	_, listed, skipped, err = stageListing(t, security.NewPatternScrubber(), []rawTool{
		{Name: "echo", Description: "first", InputSchema: first},
		{Name: "other", InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Name: "echo", InputSchema: json.RawMessage(`[]`)},
	})
	if err != nil {
		t.Fatalf("stage with unwrappable duplicate: %v", err)
	}
	if len(listed) != 2 || listed[0].Remote != "echo" {
		t.Fatalf("listed = %+v, want echo and other", listed)
	}
	if want := (SkippedTools{Total: 1, Tools: []SkippedTool{{Position: 3, Name: "echo", Message: "is listed more than once"}}}); skipped.Total != want.Total || !slices.Equal(skipped.Tools, want.Tools) {
		t.Fatalf("skipped = %+v, want %+v", skipped, want)
	}
}

// A skipped entry's name is cut to maxSkippedNameBytes on a rune boundary,
// and a credential anywhere in the name withholds it, not just one in the
// kept prefix.
func TestSkippedNameIsCutAndCredentialCheckedWhole(t *testing.T) {
	const secret = "canary-name-token"
	deep := strings.Repeat(`{"type":"array","items":`, 40) + `{"type":"string"}` + strings.Repeat("}", 40)
	c := &Client{scrub: security.NewScrubber([]string{secret})}
	long := "a" + strings.Repeat("é", 200)
	_, skipped := c.buildListing([]rawTool{{Name: long, InputSchema: json.RawMessage(deep)}})
	if skipped.Total != 1 || len(skipped.Tools) != 1 {
		t.Fatalf("skipped = %+v, want one entry", skipped)
	}
	name := skipped.Tools[0].Name
	if len(name) != maxSkippedNameBytes-1 || !utf8.ValidString(name) || !strings.HasPrefix(name, "aé") {
		t.Fatalf("name len %d: %q, want %d valid bytes", len(name), name, maxSkippedNameBytes-1)
	}

	_, skipped = c.buildListing([]rawTool{{Name: strings.Repeat("a", 300) + secret, InputSchema: json.RawMessage(deep)}})
	if skipped.Total != 1 || skipped.Tools[0].Name != "" ||
		skipped.Tools[0].Message != "its name contains a credential, so the name is not shown" {
		t.Fatalf("skipped = %+v, want the long credential-bearing name withheld", skipped.Tools)
	}

	// The wrap-failure path cuts the name the same way.
	_, _, skipped, err := stageListing(t, security.NewPatternScrubber(), []rawTool{
		{Name: long, InputSchema: json.RawMessage(`[]`)},
		{Name: "fine", InputSchema: json.RawMessage(`{"type":"object"}`)},
	})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if len(skipped.Tools) != 1 || len(skipped.Tools[0].Name) != maxSkippedNameBytes-1 || !utf8.ValidString(skipped.Tools[0].Name) {
		t.Fatalf("skipped = %+v, want the wrap-failure name cut", skipped)
	}
}

func TestSkippedMessageIsScrubbedAndCut(t *testing.T) {
	const secret = "canary-message-token"
	c := &Client{scrub: security.NewScrubber([]string{secret})}
	// "xy" plus the redaction marker is an odd number of bytes, so the
	// 256-byte cut lands inside a two-byte rune and must step back one.
	got := c.skippedMessage("xy" + secret + strings.Repeat("é", 200))
	if strings.Contains(got, secret) || len(got) != maxSkippedMessageBytes-1 ||
		!utf8.ValidString(got) || !strings.HasSuffix(got, "é") {
		t.Fatalf("message len %d: %q", len(got), got)
	}
}

func TestNameHelpers(t *testing.T) {
	if got := CatalogID("gh", "search_issues"); got != "gh:search_issues" {
		t.Fatalf("CatalogID = %q", got)
	}
}

func TestServerPrefix(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"GitHub MCP", "GitHub_MCP"},
		{"GitHub MCP (work)", "GitHub_MCP_work"},
		{"Résumé", "R_sum"},
		{"com.stripe/mcp", "com_stripe_mcp"},
		{"🚀 Launchpad", "Launchpad"},
		{"日本語 MCP", "MCP"},
		{"  -  GitHub  -  ", "-_GitHub_-"},
		{"a_ b", "a_b"},
		{"iOS", "iOS"},
		{strings.Repeat("a", 40), strings.Repeat("a", maxServerPrefixLen)},
		{strings.Repeat("- ", 16) + "a", strings.Repeat("-_", 15) + "-"},
		{strings.Repeat("é", 40) + "a", "a"},
	} {
		if got := ServerPrefix(tc.name); got != tc.want {
			t.Errorf("ServerPrefix(%q) = %q, want %q", tc.name, got, tc.want)
		}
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

func TestValidateWrapsConfigError(t *testing.T) {
	err := ServerConfig{Transport: TransportStdio}.Validate()
	var cfgErr *ConfigError
	if !errors.As(err, &cfgErr) {
		t.Fatalf("Validate error = %v, want *ConfigError", err)
	}
	if cfgErr.Error() == "" {
		t.Error("ConfigError has no message")
	}
	if err := (ServerConfig{Transport: TransportStdio, Command: "/bin/true"}).Validate(); err != nil {
		t.Fatalf("valid config Validate = %v, want nil", err)
	}
}
