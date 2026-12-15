package security

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// kindsOf lists the finding kinds in order.
func kindsOf(findings []Finding) []string {
	out := make([]string, 0, len(findings))
	for _, f := range findings {
		out = append(out, f.Kind)
	}
	return out
}

// Known values are replaced by their static marker — never by a
// preview of the value.
func TestScrubKnownValues(t *testing.T) {
	s := NewScrubber([]string{"s3cr3t-value"})
	out, findings := s.ScrubString("Authorization: Bearer s3cr3t-value / trailing")
	if strings.Contains(out, "s3cr3t-value") {
		t.Fatalf("known value survived: %q", out)
	}
	if want := "[REDACTED:secret]"; !strings.Contains(out, want) {
		t.Fatalf("result %q lacks %q", out, want)
	}
	if got := kindsOf(findings); !slices.Equal(got, []string{KnownKind}) {
		t.Fatalf("findings = %v, want [secret]", got)
	}
}

// A secret split by truncation is still matched whole: the scrubber
// runs on the untruncated string, so the marker lands before any
// clipping can break the value.
func TestScrubLongestFirst(t *testing.T) {
	// "abcdef123456" contains "abcdef"; both are known values.
	s := NewScrubber([]string{"abcdef", "abcdef123456"})
	out, _ := s.ScrubString("token=abcdef123456")
	if strings.Contains(out, "abcdef") {
		t.Fatalf("short value matched inside the long one: %q", out)
	}
	if want := "token=" + marker(KnownKind); out != want {
		t.Fatalf("result = %q, want %q", out, want)
	}
}

// Encoded spellings are covered: a URL-encoded value and a Basic-auth
// base64 pair must both redact.
func TestScrubEncodedVariants(t *testing.T) {
	s := NewScrubber([]string{"p@ss:w/rd"})
	for _, probe := range []string{
		"p@ss:w/rd",
		"p%40ss%3Aw%2Frd", // url.QueryEscape
		"cEBzczp3L3Jk",    // base64("p@ss:w/rd")
	} {
		out, findings := s.ScrubString("v=" + probe + ";")
		if strings.Contains(out, probe) {
			t.Errorf("%q survived scrubbing: %q", probe, out)
		}
		if len(findings) == 0 {
			t.Errorf("%q produced no finding", probe)
		}
	}
}

// Every recognizable credential shape is caught, and clean text stays
// byte-identical so sanitization never rewrites safe content.
func TestScrubPatterns(t *testing.T) {
	s := NewPatternScrubber()
	cases := []struct {
		name string
		in   string
		kind string
	}{
		{"openai", "key sk-abcdefghijklmnop1234 here", "api_key"},
		{"openai project", "sk-proj-abcdefghijklmnop1234567890AB", "api_key"},
		{"anthropic", "sk-ant-api03-abcdefghijklmnop1234567890", "api_key"},
		{"stripe live", "sk_" + "live_" + strings.Repeat("0123456789abcdef", 2), "api_key"},
		{"stripe live mixed-case", "sk_" + "live_AbCdEf0123GhIjKlMnOpQr", "api_key"},
		{"stripe restricted", "rk_" + "live_AbCdEf0123GhIjKlMnOpQr", "api_key"},
		{"stripe webhook", "whsec_" + "AbCdEf0123GhIjKlMnOpQrStUv", "webhook_secret"},
		{"ghp", "ghp_0123456789abcdefghijKLMN", "github_token"},
		{"gho", "gho_0123456789abcdefghijKLMN", "github_token"},
		{"ghu", "ghu_" + strings.Repeat("0123456789", 4), "github_token"},
		{"pat", "github_pat_" + "11ABCDEFG0123456789_abcdefghijklmnop", "github_token"},
		{"google", "AIza" + strings.Repeat("SyA-BCdefGHij", 3), "google_key"},
		{"gitlab", "glpat-" + "0123456789abcdefghij", "gitlab_token"},
		{"npm", "npm_" + strings.Repeat("0123456789", 4), "npm_token"},
		{"aws", "AKIA" + "IOSFODNN7EXAMPLE", "aws_key"},
		{"slack", "xoxb-" + "123456789012-abcdefghijklmnop", "slack_token"},
		{"dburl", "postgres://user:hunter2@db.internal:5432/app", "db_url"},
		{"jwt", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U", "bearer"},
		{"pem", "-----BEGIN RSA PRIVATE KEY-----", "private_key"},
	}
	for _, tc := range cases {
		out, findings := s.ScrubString(tc.in)
		if out == tc.in {
			t.Errorf("%s: unchanged, want redaction", tc.name)
			continue
		}
		if strings.Contains(out, "hunter2") || strings.Contains(out, "MIIEow") ||
			strings.Contains(out, "IOSFODNN") || strings.Contains(out, "abcdefghijklmnop") {
			t.Errorf("%s: matched content leaked: %q", tc.name, out)
		}
		if !slices.Contains(kindsOf(findings), tc.kind) {
			t.Errorf("%s: findings = %v, want kind %q", tc.name, kindsOf(findings), tc.kind)
		}
	}

	clean := "no credentials here, just prose about hooks"
	if out, findings := s.ScrubString(clean); out != clean || len(findings) != 0 {
		t.Fatalf("clean text rewritten: %q %v", out, findings)
	}

	// A bare prefix is not a secret: the rule shapes are complete.
	for _, probe := range []string{"sk-", "ghp_", "AKIA", "xoxb-"} {
		if out, _ := s.ScrubString(probe); out != probe {
			t.Errorf("bare prefix %q redacted to %q", probe, out)
		}
	}
}

// Findings are deduplicated by kind: an audit record counts kinds, not
// occurrences, so a hostile body cannot inflate the count column.
func TestScrubFindingsDeduplicated(t *testing.T) {
	s := NewScrubber([]string{"aaaaaaaa"})
	_, findings := s.ScrubString("aaaaaaaa aaaaaaaa aaaaaaaa")
	if len(findings) != 1 {
		t.Fatalf("findings = %v, want one per kind", kindsOf(findings))
	}
}

// Structured output is scrubbed per string, never as flat text: a known
// numeric token must not rewrite unrelated numbers.
func TestScrubJSONLeavesNumbersAlone(t *testing.T) {
	s := NewScrubber([]string{"12345678"})

	const numeric = `{"n":1234567890}`
	if out, findings, ok := s.ScrubJSON(numeric); !ok || out != numeric || len(findings) != 0 {
		t.Fatalf("numeric doc = %q %v %v, want unchanged %q", out, kindsOf(findings), ok, numeric)
	}

	out, findings, ok := s.ScrubJSON(`{"tok":"12345678"}`)
	if !ok {
		t.Fatal("ok = false for valid JSON")
	}
	if want := `{"tok":"[REDACTED:secret]"}`; out != want {
		t.Fatalf("out = %q, want %q", out, want)
	}
	if got := kindsOf(findings); !slices.Equal(got, []string{KnownKind}) {
		t.Fatalf("findings = %v, want [secret]", got)
	}
}

// Keys and nested strings are scrubbed, and the result stays valid JSON.
func TestScrubJSONKeysAndNesting(t *testing.T) {
	s := NewScrubber([]string{"s3cr3t-value"})
	out, findings, ok := s.ScrubJSON(`{"s3cr3t-value":[{"k":"x","v":"s3cr3t-value"}]}`)
	if !ok {
		t.Fatal("ok = false for valid JSON")
	}
	if !json.Valid([]byte(out)) {
		t.Fatalf("output is not valid JSON: %q", out)
	}
	if strings.Contains(out, "s3cr3t-value") {
		t.Fatalf("secret survived: %q", out)
	}
	if want := `{"[REDACTED:secret]":[{"k":"x","v":"[REDACTED:secret]"}]}`; out != want {
		t.Fatalf("out = %q, want %q", out, want)
	}
	if got := kindsOf(findings); !slices.Equal(got, []string{KnownKind}) {
		t.Fatalf("findings = %v, want [secret]", got)
	}
}

// Non-JSON input is reported, not rewritten: the caller falls back to
// flat-text scrubbing.
func TestScrubJSONRejectsNonJSON(t *testing.T) {
	s := NewScrubber([]string{"s3cr3t-value"})
	const in = "s3cr3t-value: not json"
	out, findings, ok := s.ScrubJSON(in)
	if ok {
		t.Fatalf("ok = true for non-JSON input")
	}
	if out != in || findings != nil {
		t.Fatalf("out = %q findings = %v, want unchanged input and no findings", out, kindsOf(findings))
	}
}

// Malformed tool arguments still scrub escaped spellings: the escapes
// are decoded for the match pass and only the matched raw range is
// replaced, every other byte stays as written.
func TestScrubEscapedUnicodeSpelling(t *testing.T) {
	s := NewScrubber([]string{"tenant-custom-key-7f2c9"})
	raw := `{"q":"tenant-custom-key-7f2c\u0039`
	if _, _, ok := s.ScrubJSON(raw); ok {
		t.Fatalf("fixture must be malformed JSON")
	}
	want := `{"q":"[REDACTED:secret]`
	out, findings := s.ScrubEscaped(raw)
	if out != want {
		t.Fatalf("ScrubEscaped = %q, want %q", out, want)
	}
	if len(findings) == 0 || findings[0].Kind != KnownKind {
		t.Fatalf("findings = %v, want [secret]", kindsOf(findings))
	}
	// Without escapes the same call is the plain scrub.
	if out, _ := s.ScrubEscaped(`{"q":"tenant-custom-key-7f2c9`); out != want {
		t.Fatalf("literal ScrubEscaped = %q, want %q", out, want)
	}
	// A pattern spelled with escapes is caught the same way.
	p := NewPatternScrubber()
	if out, _ := p.ScrubEscaped(`token sk-\u0041BCDEFGHIJKLMNOP`); strings.Contains(out, `\u0041`) {
		t.Fatalf("escaped pattern spelling survived: %q", out)
	}
	// Overlapping matches redact their union: a known value that runs
	// past a shape match keeps no tail.
	overlap := NewScrubber([]string{"ABCDEFGHIJKLMNOPQRSTUV-long-tail-9f8e7d"})
	if out, _ := overlap.ScrubEscaped(`sk-\u0041BCDEFGHIJKLMNOPQRSTUV-long-tail-9f8e7d`); out != "[REDACTED:secret]" {
		t.Fatalf("overlapping known value kept a tail: %q", out)
	}
	// JSON \/ decodes for the match pass, and an escaped backslash is
	// not an escape start: it neither hides a secret nor invents a shape.
	slash := NewScrubber([]string{"p@ss/w/rd"})
	if out, _ := slash.ScrubEscaped(`{"pw":"p@ss\/w\/rd"`); out != `{"pw":"[REDACTED:secret]"` {
		t.Fatalf("escaped slash spelling survived: %q", out)
	}
	if out, _ := p.ScrubEscaped(`\\u0073k-ABCDEFGHIJKLMNOPQRSTUV`); out != `\\u0073k-ABCDEFGHIJKLMNOPQRSTUV` {
		t.Fatalf("escaped backslash was decoded as an escape: %q", out)
	}
	// Raw literal known spellings that themselves contain escape-like
	// text stay matched even when the input also carries escapes: the
	// match pass covers both the raw input and the decoded view.
	for _, tc := range []struct {
		name, secret, raw, want string
	}{
		{"backslash-slash", `a\/b`, `x a\/b y`, `x [REDACTED:secret] y`},
		{"double-backslash plus unicode", `a\\b`, `x a\\b y \u00a9`, `x [REDACTED:secret] y \u00a9`},
		{"backslash-u text", `a\u0041`, `x a\u0041 y`, `x [REDACTED:secret] y`},
		{"backslash plus literal ampersand", `a\b&c`, `x a\\b&c y`, `x [REDACTED:secret] y`},
	} {
		rs := NewScrubber([]string{tc.secret})
		out, findings := rs.ScrubEscaped(tc.raw)
		if out != tc.want || len(findings) != 1 || findings[0].Kind != KnownKind {
			t.Fatalf("%s: ScrubEscaped = %q findings=%v, want %q [secret]", tc.name, out, kindsOf(findings), tc.want)
		}
	}
}

// A write guard admits only high-confidence matches: a recognized
// credential shape, or a known value at least minRunes long. Short known
// values stay redactable in text but cannot make opaque ids or base64
// signatures unwritable by coincidence.
func TestHighConfidenceFindingsIn(t *testing.T) {
	s := NewScrubber([]string{"1", "canary-leak-7f2c-0001"})
	tree := map[string]any{
		"call_id":   "call-1a2b",
		"signature": "q83v1Q0x",
	}
	if got := s.HighConfidenceFindingsIn(tree, 16); len(got) != 0 {
		t.Fatalf("short known value flagged: %v", kindsOf(got))
	}

	tree["signature"] = "sig/canary-leak-7f2c-0001"
	if got := kindsOf(s.HighConfidenceFindingsIn(tree, 16)); !slices.Equal(got, []string{KnownKind}) {
		t.Fatalf("long known value findings = %v, want [secret]", got)
	}

	tree["signature"] = "sig sk_live_QX9SLYN1SZV7wxyz0"
	if got := kindsOf(s.HighConfidenceFindingsIn(tree, 16)); !slices.Equal(got, []string{"api_key"}) {
		t.Fatalf("pattern findings = %v, want [api_key]", got)
	}

	// Object keys are inspected, like ScrubFindingsIn.
	if got := s.HighConfidenceFindingsIn(map[string]any{"canary-leak-7f2c-0001": true}, 16); len(got) != 1 {
		t.Fatalf("key value not flagged: %v", kindsOf(got))
	}

	// A known value that is a substring of the redaction marker does
	// not flag the marker itself.
	m := NewScrubber([]string{"REDACTED:secret]"})
	if got := m.HighConfidenceFindingsIn(map[string]any{"signature": "[REDACTED:secret]"}, 16); len(got) != 0 {
		t.Fatalf("the redaction marker flagged itself: %v", kindsOf(got))
	}

	// A shape match inside a larger token run is a ciphertext
	// coincidence, not a credential: encryptions are URL-safe base64.
	blob := "gAAAAABo" + strings.Repeat("x", 40) + "sk-ABCDEFGHIJKLMNOP" + strings.Repeat("y", 40)
	if got := s.HighConfidenceFindingsIn(map[string]any{"signature": blob}, 16); len(got) != 0 {
		t.Fatalf("a key shape inside a ciphertext blob flagged: %v", kindsOf(got))
	}
	if got := s.HighConfidenceFindingsIn(map[string]any{"text": "token: sk-ABCDEFGHIJKLMNOP"}, 16); len(got) != 1 {
		t.Fatalf("a delimited key shape not flagged: %v", kindsOf(got))
	}
	// Identifier affixes around a shape are still a credential: filenames,
	// markdown emphasis, and query values glue shapes to short token runs.
	for _, text := range []string{
		"AKIAIOSFODNN7EXAMPLE_backup",
		"sk-ABCDEFGHIJKLMNOPQRSTUV-suffix",
		"_sk-ant-api03-abcdefghijklmnopqrstuvwxyz_",
		"_sk-ABCDEFGHIJKLMNOPQRSTUV_",
		"KEY_sk-ABCDEFGHIJKLMNOP",
	} {
		if got := s.HighConfidenceFindingsIn(map[string]any{"text": text}, 16); len(got) == 0 {
			t.Fatalf("token-adjacent key shape not flagged: %q", text)
		}
	}

	// The floor measures the known value itself, never a spelling that
	// grew past it: this 13-rune value's JSON spelling is 33 runes.
	short := NewScrubber([]string{"abc<def>gh<i>"})
	spelling := jsonSpelling("abc<def>gh<i>")
	if len([]rune(spelling)) < 16 {
		t.Fatalf("fixture spelling %q must exceed the floor", spelling)
	}
	if got := short.HighConfidenceFindingsIn(map[string]any{"sig": spelling}, 16); len(got) != 0 {
		t.Fatalf("short known value's escaped spelling flagged: %v", kindsOf(got))
	}
	// A short value's encoded spelling that is also a long literal keeps
	// the longer origin: the guard still flags the literal.
	literal := strings.Repeat("%3C", 14)
	dup := NewScrubber([]string{"<<<<<<<<<<<<<<"})
	dup.Watch(NewSecretSet(literal))
	if got := dup.HighConfidenceFindingsIn(map[string]any{"sig": "x" + literal + "y"}, 16); len(got) != 1 {
		t.Fatalf("duplicate spelling lost its long literal origin: %v", kindsOf(got))
	}

	// Numeric leaves answer to the same floor.
	n := NewScrubber([]string{"12345678901234567890", "12345"})
	if got := n.HighConfidenceFindingsIn(map[string]any{"n": json.Number("12345678901234567890")}, 16); len(got) != 1 {
		t.Fatalf("long numeric known value not flagged: %v", kindsOf(got))
	}
	if got := n.HighConfidenceFindingsIn(map[string]any{"n": json.Number("1.234567890123456789e19")}, 16); len(got) != 1 {
		t.Fatalf("alternate numeric spelling not flagged: %v", kindsOf(got))
	}
	if got := n.HighConfidenceFindingsIn(map[string]any{"n": json.Number("12345")}, 16); len(got) != 0 {
		t.Fatalf("short numeric known value flagged: %v", kindsOf(got))
	}
}

// A run-specific known value added with PlusKnown is caught inside JSON
// escapes: the structured walk decodes the spelling and matches the value.
func TestPlusKnownRedactsEscapedSpelling(t *testing.T) {
	const key = "tenant<key>&1"
	s := NewPatternScrubber().PlusKnown(key)
	in := `{"q":"tenant\u003ckey\u003e\u00261"}`
	out, findings, ok := s.ScrubJSON(in)
	if !ok {
		t.Fatal("ScrubJSON rejected a valid document")
	}
	if strings.Contains(out, "tenant") || strings.Contains(out, `\u003c`) {
		t.Fatalf("escaped known value survived: %q", out)
	}
	if !strings.Contains(out, marker(KnownKind)) {
		t.Fatalf("result %q lacks the marker", out)
	}
	if len(findings) == 0 {
		t.Fatal("no findings for the escaped known value")
	}
}

// A known value's JSON spelling is redacted from flat text too: a
// field that carries a JSON document keeps no recoverable spelling.
func TestScrubJSONSpellingInFlatText(t *testing.T) {
	const key = "tenant-custom<key>&1"
	s := NewScrubber([]string{key})
	out, findings := s.ScrubString(`{"q":"tenant-custom\u003ckey\u003e\u00261"}`)
	if strings.Contains(out, "tenant-custom") || strings.Contains(out, `\u003c`) {
		t.Fatalf("escaped spelling survived: %q", out)
	}
	if want := `{"q":"[REDACTED:secret]"}`; out != want {
		t.Fatalf("out = %q, want %q", out, want)
	}
	if got := kindsOf(findings); !slices.Equal(got, []string{KnownKind}) {
		t.Fatalf("findings = %v, want [secret]", got)
	}
}
