// Package security holds the host's boundary primitives: secret
// scrubbing, canonical JSON, schema complexity limits, and destination
// classification. Pure
// functions and small structs — every caller (mcp, mcpserver,
// tooladmission, gateway) uses the same implementation, so a policy
// cannot drift between paths.
package security

import (
	"encoding/json"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"
)

// Redaction markers are static: a kind, never a prefix, suffix or any
// other shadow of the matched content.
const KnownKind = "secret"

// Finding is one redaction that happened: the classified kind only,
// never the matched value.
type Finding struct {
	Kind string
}

// Scrubber replaces known secret values and high-confidence credential
// patterns with static markers.
type Scrubber struct {
	// base is the construction-time known set: registered spellings,
	// longest first, and the JSON-number comparison set.
	base *knownSet
	// patterns run after known values: a recognized shape is a leak
	// even when its value was never registered.
	patterns []pattern
	// watched are live value sets (rotating OAuth grants); fixed at
	// build time, before first use.
	watched []*SecretSet

	// mu guards the merged view below.
	mu sync.Mutex
	// merged is one longest-first match list over base and every
	// watched set: a longer watched token must redact before a shorter
	// static value inside it can split it.
	merged *knownSet
	// mergedSrc records the watched snapshots merged was built from:
	// Replace stores a new pointer, so identity alone tells whether the
	// cached merge is still current. One atomic load per set per scrub.
	mergedSrc []*knownSet
}

type pattern struct {
	kind string
	re   *regexp.Regexp
}

// patternBattery is the validated set: complete rule shapes, no
// prefix-only heuristics, no fuzzy matching. Compiled once; regexes are
// safe for concurrent use, so every scrubber shares the slice.
var patternBattery = func() []pattern {
	must := func(kind, expr string) pattern {
		return pattern{kind: kind, re: regexp.MustCompile(expr)}
	}
	return []pattern{
		must("private_key", `(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
		must("private_key", `-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`),
		must("db_url", `[A-Za-z][A-Za-z0-9+.\-]*://[^/\s:@]+:[^/\s@]+@[^\s/]+`),
		must("github_token", `github_pat_[A-Za-z0-9_]{20,}`),
		must("github_token", `ghp_[A-Za-z0-9]{20,}`),
		must("github_token", `gho_[A-Za-z0-9]{20,}`),
		must("github_token", `gh[pousr]_[0-9A-Za-z]{36,}`),
		must("aws_key", `AKIA[0-9A-Z]{16}`),
		must("google_key", `AIza[0-9A-Za-z_-]{30,}`),
		must("gitlab_token", `glpat-[0-9A-Za-z-]{20,}`),
		must("npm_token", `npm_[0-9A-Za-z]{30,}`),
		must("slack_token", `xox[baprs]-[A-Za-z0-9-]{10,}`),
		must("bearer", `eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{5,}`),
		must("api_key", `sk-[A-Za-z0-9]{16,}`),
		must("api_key", `sk-(proj|ant)-[A-Za-z0-9_-]{16,}`),
		must("api_key", `sk_live_[0-9A-Za-z]{16,}`),
		must("api_key", `rk_live_[0-9A-Za-z]{16,}`),
		must("webhook_secret", `whsec_[0-9A-Za-z]{24,}`),
	}
}()

// NewPatternScrubber scrubs recognizable credential shapes only —
// the path for text whose exact secret values are not known (listings,
// diagnostics, tool metadata).
func NewPatternScrubber() *Scrubber {
	return &Scrubber{patterns: patternBattery}
}

// NewScrubber scrubs exact known values plus the pattern battery. Each
// value also registers its URL-encoded spelling, its JSON spelling, and,
// for `user:pass` shaped values, its Basic-auth base64 form — the
// representations that actually reach the wire.
func NewScrubber(knownValues []string) *Scrubber {
	return &Scrubber{
		base:     compileKnown(knownValues),
		patterns: patternBattery,
	}
}

// PlusKnown returns a scrubber that also redacts values, sharing the
// pattern battery and any watched sets. Use it to make a run-specific
// value — a provider credential — a known secret for that run's copies;
// the structured walk then catches escaped spellings an exact string
// replacement misses.
func (s *Scrubber) PlusKnown(values ...string) *Scrubber {
	if s == nil || len(values) == 0 {
		return s
	}
	out := &Scrubber{patterns: s.patterns, watched: s.watched}
	out.base = mergeKnown(s.base, []*knownSet{compileKnown(values)})
	return out
}

// Watch makes the scrubber follow sets: their values redact exactly
// like known ones, including values a Replace installs later, and a
// changed set re-merges the match list. Call it while the scrubber is
// still private to its builder — before the first concurrent use.
func (s *Scrubber) Watch(sets ...*SecretSet) {
	for _, set := range sets {
		if set != nil {
			s.watched = append(s.watched, set)
		}
	}
}

// matchSet returns the longest-first match list to scrub with: the
// static values merged with every watched set. The merge is rebuilt
// only when a watched set published a new snapshot, not per scrub.
func (s *Scrubber) matchSet() *knownSet {
	if len(s.watched) == 0 {
		if s.base == nil {
			return emptyKnownSet
		}
		return s.base
	}
	sets := make([]*knownSet, len(s.watched))
	for i, set := range s.watched {
		sets[i] = set.snapshot()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.merged != nil && slices.Equal(s.mergedSrc, sets) {
		return s.merged
	}
	s.mergedSrc = sets
	s.merged = mergeKnown(s.base, sets)
	return s.merged
}

// canonicalNumber returns one spelling for every JSON number literal
// that denotes the same value — 12345, 12345.0 and 1.2345e4 all
// compare equal. Anything that is not a number returns "".
func canonicalNumber(literal string) string {
	r, ok := new(big.Rat).SetString(literal)
	if !ok {
		return ""
	}
	if r.IsInt() {
		return r.Num().String()
	}
	return r.RatString()
}

// ScrubString returns the sanitized copy and the findings that
// produced it. Redaction is one-way: the caller only ever sees the
// marker form.
func (s *Scrubber) ScrubString(in string) (string, []Finding) {
	if in == "" || s == nil {
		return in, nil
	}
	out := in
	var findings []Finding
	note := func(kind string) {
		if !slices.ContainsFunc(findings, func(f Finding) bool { return f.Kind == kind }) {
			findings = append(findings, Finding{Kind: kind})
		}
	}
	for _, v := range s.matchSet().known {
		if !strings.Contains(out, v) {
			continue
		}
		out = strings.ReplaceAll(out, v, marker(KnownKind))
		note(KnownKind)
	}
	for _, p := range s.patterns {
		if !p.re.MatchString(out) {
			continue
		}
		out = p.re.ReplaceAllString(out, marker(p.kind))
		note(p.kind)
	}
	return out, findings
}

// marker renders one redaction placeholder for a kind.
func marker(kind string) string {
	return "[REDACTED:" + kind + "]"
}

// ScrubEscaped scrubs one text whose spellings may use JSON \uXXXX
// escapes — the shape malformed tool arguments take. It decodes the
// escapes (other bytes stay as written), finds known values and pattern
// matches in both the decoded text and the raw text, and replaces only
// the matched raw ranges with the static markers, so no other byte of
// the caller's text changes.
func (s *Scrubber) ScrubEscaped(in string) (string, []Finding) {
	if in == "" || s == nil {
		return in, nil
	}
	if !strings.Contains(in, "\\u") && !strings.Contains(in, "\\/") && !strings.Contains(in, "\\\\") {
		return s.ScrubString(in)
	}
	decoded, rawIdx, escaped := unescapeUnicode(in)
	if !escaped {
		return s.ScrubString(in)
	}
	type span struct {
		lo, hi int // raw byte range
		kind   string
	}
	var spans []span
	set := s.matchSet()
	collect := func(text string, index func(int) int) {
		add := func(lo, hi int, kind string) {
			if lo < hi {
				spans = append(spans, span{index(lo), index(hi), kind})
			}
		}
		for _, v := range set.known {
			if v == "" {
				continue
			}
			for from := 0; from < len(text); {
				i := strings.Index(text[from:], v)
				if i < 0 {
					break
				}
				add(from+i, from+i+len(v), KnownKind)
				from += i + len(v)
			}
		}
		for _, p := range s.patterns {
			for _, loc := range p.re.FindAllStringIndex(text, -1) {
				add(loc[0], loc[1], p.kind)
			}
		}
	}
	collect(decoded, func(i int) int { return rawIdx[i] })
	collect(in, func(i int) int { return i })
	if len(spans) == 0 {
		return in, nil
	}
	slices.SortFunc(spans, func(a, b span) int {
		if a.lo != b.lo {
			return a.lo - b.lo
		}
		return b.hi - a.hi
	})
	var out strings.Builder
	out.Grow(len(in))
	var findings []Finding
	pos := 0
	for i := 0; i < len(spans); {
		// Overlapping matches merge into one span: a known value that
		// continues past a shape match is still redacted whole, and a
		// known-value match keeps its kind.
		merged := spans[i]
		for i++; i < len(spans) && spans[i].lo <= merged.hi; i++ {
			if spans[i].hi > merged.hi {
				merged.hi = spans[i].hi
			}
			if spans[i].kind == KnownKind {
				merged.kind = KnownKind
			}
		}
		out.WriteString(in[pos:merged.lo])
		out.WriteString(marker(merged.kind))
		findings = noteFindings(findings, []Finding{{Kind: merged.kind}})
		pos = merged.hi
	}
	out.WriteString(in[pos:])
	return out.String(), findings
}

// unescapeUnicode decodes JSON \uXXXX escapes (surrogate pairs included)
// and \/ escapes, treats \\ as one literal backslash, and leaves every
// other byte as written. rawIdx maps each decoded byte, plus a final
// sentinel, to its offset in in.
func unescapeUnicode(in string) (string, []int, bool) {
	var b strings.Builder
	b.Grow(len(in))
	rawIdx := make([]int, 0, len(in)+1)
	escaped := false
	for i := 0; i < len(in); {
		if in[i] != '\\' || i+1 >= len(in) {
			b.WriteByte(in[i])
			rawIdx = append(rawIdx, i)
			i++
			continue
		}
		switch in[i+1] {
		case '\\':
			// An escaped backslash is one literal backslash; the next
			// byte is not an escape start.
			escaped = true
			b.WriteByte('\\')
			rawIdx = append(rawIdx, i)
			i += 2
			continue
		case '/':
			escaped = true
			b.WriteByte('/')
			rawIdx = append(rawIdx, i)
			i += 2
			continue
		case 'u':
			if i+6 <= len(in) {
				if v, err := strconv.ParseUint(in[i+2:i+6], 16, 32); err == nil {
					r, end := rune(v), i+6
					if utf16.IsSurrogate(r) && end+6 <= len(in) && in[end] == '\\' && in[end+1] == 'u' {
						if low, err2 := strconv.ParseUint(in[end+2:end+6], 16, 32); err2 == nil {
							if pair := utf16.DecodeRune(r, rune(low)); pair != utf8.RuneError {
								r, end = pair, end+6
							}
						}
					}
					escaped = true
					start := b.Len()
					b.WriteRune(r)
					for k := start; k < b.Len(); k++ {
						rawIdx = append(rawIdx, i)
					}
					i = end
					continue
				}
			}
		}
		b.WriteByte(in[i])
		rawIdx = append(rawIdx, i)
		i++
	}
	rawIdx = append(rawIdx, len(in))
	return b.String(), rawIdx, escaped
}

// ScrubJSON redacts known values and pattern matches inside string values
// and keys of a JSON document, leaving numbers untouched, and re-encodes
// compactly with sorted keys. ok=false when in is not valid JSON.
//
// Structured output must never be scrubbed as flat text: a numeric token
// that happens to equal a known value would corrupt unrelated numbers,
// and replacing inside JSON syntax could produce invalid JSON.
func (s *Scrubber) ScrubJSON(in string) (out string, findings []Finding, ok bool) {
	if s == nil {
		return in, nil, false
	}
	if !json.Valid([]byte(in)) {
		return in, nil, false
	}
	// Fast path: when the document carries no escape sequences, the
	// raw-text scan sees every string in full — a clean scan means
	// nothing to rewrite, and the decode-and-rewrite pass is skipped.
	// Escaped spellings (c\u0061nary) only decode inside the structured
	// walk, so any backslash takes the full path.
	if !strings.ContainsRune(in, '\\') {
		if _, fast := s.ScrubString(in); len(fast) == 0 {
			return in, nil, true
		}
	}
	dec := json.NewDecoder(strings.NewReader(in))
	dec.UseNumber()
	var tree any
	if err := dec.Decode(&tree); err != nil {
		return in, nil, false
	}
	scrubbed, findings := s.scrubValue(tree)
	encoded, err := json.Marshal(scrubbed)
	if err != nil {
		return in, nil, false
	}
	return string(encoded), findings, true
}

// scrubValue walks one decoded JSON value, scrubbing every string —
// object keys included — and leaving numbers and booleans untouched.
func (s *Scrubber) scrubValue(v any) (any, []Finding) {
	switch value := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(value))
		var findings []Finding
		for k, item := range value {
			key, keyFindings := s.ScrubString(k)
			scrubbed, itemFindings := s.scrubValue(item)
			out[key] = scrubbed
			findings = noteFindings(findings, keyFindings)
			findings = noteFindings(findings, itemFindings)
		}
		return out, findings
	case []any:
		out := make([]any, len(value))
		var findings []Finding
		for i, item := range value {
			scrubbed, itemFindings := s.scrubValue(item)
			out[i] = scrubbed
			findings = noteFindings(findings, itemFindings)
		}
		return out, findings
	case string:
		return s.ScrubString(value)
	default:
		return value, nil
	}
}

// ScrubFindingsIn reports the redaction kinds a decoded JSON value needs,
// without rewriting it: every string and object key is inspected, and
// numeric leaves are compared against the known values' spellings —
// exact first, then by canonical value, so an alternate literal
// (1.2345e4 for 12345) is still that credential.
// The path for authority-bearing input that must be rejected rather
// than sanitized.
func (s *Scrubber) ScrubFindingsIn(value any) []Finding {
	if s == nil {
		return nil
	}
	var findings []Finding
	var walk func(v any)
	walk = func(v any) {
		switch value := v.(type) {
		case map[string]any:
			for k, item := range value {
				_, keyFindings := s.ScrubString(k)
				findings = noteFindings(findings, keyFindings)
				walk(item)
			}
		case []any:
			for _, item := range value {
				walk(item)
			}
		case string:
			_, itemFindings := s.ScrubString(value)
			findings = noteFindings(findings, itemFindings)
		case json.Number:
			if s.knownNumber(value) {
				findings = noteFindings(findings, []Finding{{Kind: KnownKind}})
			}
		}
	}
	walk(value)
	return findings
}

// HighConfidenceFindingsIn reports the credential kinds a decoded JSON
// value needs for a write guard: a recognized credential shape outside a
// longer token run, or a known value at least minRunes runes long.
// Shorter known values stay redactable in ordinary text but cannot make
// opaque data unwritable: call IDs, statuses, and base64 signatures
// routinely contain them by coincidence. A known value that is a
// substring of the redaction marker is never matched: a stored copy
// carrying the marker cannot fail on its own redaction.
func (s *Scrubber) HighConfidenceFindingsIn(value any, minRunes int) []Finding {
	if s == nil || minRunes <= 0 {
		return nil
	}
	set := s.matchSet()
	known := set.known
	// knownRunes is the length of the value a spelling was compiled from:
	// a short secret whose escaped or encoded spelling grew past the
	// floor is still a short secret. A spelling with no recorded origin
	// stays below any positive floor.
	knownRunes := func(spelling string) int {
		return set.originRunes[spelling]
	}
	var findings []Finding
	var walk func(any)
	walk = func(v any) {
		switch value := v.(type) {
		case map[string]any:
			for k, item := range value {
				walk(k)
				walk(item)
			}
		case []any:
			for _, item := range value {
				walk(item)
			}
		case json.Number:
			literal := value.String()
			canonical := canonicalNumber(literal)
			for _, knownValue := range known {
				if knownRunes(knownValue) < minRunes {
					continue
				}
				if knownValue == literal || (canonical != "" && canonicalNumber(knownValue) == canonical) {
					findings = noteFindings(findings, []Finding{{Kind: KnownKind}})
					break
				}
			}
		case string:
			for _, knownValue := range known {
				if knownRunes(knownValue) >= minRunes &&
					!strings.Contains(marker(KnownKind), knownValue) &&
					strings.Contains(value, knownValue) {
					findings = noteFindings(findings, []Finding{{Kind: KnownKind}})
					break
				}
			}
			for _, p := range s.patterns {
				if delimitedMatch(p.re, value) {
					findings = noteFindings(findings, []Finding{{Kind: p.kind}})
				}
			}
		}
	}
	walk(value)
	return findings
}

// tokenRunMargin is how many token bytes a run must add around a shape
// match before the match counts as text inside a longer run (a
// ciphertext blob) rather than a credential glued to identifier affixes
// (a filename suffix, a KEY_ prefix, markdown emphasis).
const tokenRunMargin = 32

// delimitedMatch reports whether re matches value outside a longer token
// run. A match embedded in a long run of base64url characters — an
// encrypted reasoning payload, say — is a coincidence, not a credential:
// the run continues past the shape by more than identifier affixes do.
func delimitedMatch(re *regexp.Regexp, value string) bool {
	for _, loc := range re.FindAllStringIndex(value, -1) {
		if tokenRunExtension(value, loc[0], loc[1]) >= tokenRunMargin {
			continue
		}
		return true
	}
	return false
}

// tokenRunExtension counts the token bytes the run continues directly
// before and after the match, stopping at tokenRunMargin: that is all
// delimitedMatch compares against.
func tokenRunExtension(value string, lo, hi int) int {
	run := 0
	for i := lo - 1; i >= 0 && isTokenByte(value[i]); i-- {
		run++
		if run >= tokenRunMargin {
			return run
		}
	}
	for i := hi; i < len(value) && isTokenByte(value[i]); i++ {
		run++
		if run >= tokenRunMargin {
			return run
		}
	}
	return run
}

// isTokenByte is the base64url alphabet plus the characters identifiers
// are built from.
func isTokenByte(b byte) bool {
	return b == '-' || b == '_' ||
		(b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// knownNumber reports whether one JSON number literal spells a known
// value — exactly, or by canonical value — in the match set.
func (s *Scrubber) knownNumber(value json.Number) bool {
	set := s.matchSet()
	for _, v := range set.known {
		if value.String() == v {
			return true
		}
	}
	c := canonicalNumber(value.String())
	_, ok := set.numericKnown[c]
	return ok
}

// noteFindings appends the kinds not already recorded, so a document
// reports each redaction kind once.
func noteFindings(into []Finding, add []Finding) []Finding {
	for _, f := range add {
		if !slices.ContainsFunc(into, func(existing Finding) bool { return existing.Kind == f.Kind }) {
			into = append(into, f)
		}
	}
	return into
}

// CredentialForms expands attachment values into every spelling that can
// reach a wire or a log: the value itself, a scheme-prefixed token's bare
// token ("Bearer <token>", "Basic <b64>", "Token <x>"), and their
// URL-encoded forms. Drives scrubber registration for a server's headers.
func CredentialForms(values []string) []string {
	forms := make([]string, 0, len(values)*2)
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		forms = append(forms, v)
		if fields := strings.Fields(v); len(fields) == 2 {
			forms = append(forms, fields[1])
		}
	}
	return forms
}
