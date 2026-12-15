package security

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"unicode/utf8"
)

// SecretSet is a live registry of exact secret values a Scrubber can
// watch. Managed OAuth grants rotate while the clients and runs built
// around them keep running, so their redaction view has to follow the
// values: Replace publishes one immutable compiled set, every watcher
// sees it on its next scrub, and a watching scrubber notices the new
// pointer without a second read that could interleave.
// A set is safe for concurrent use; the zero value is empty.
type SecretSet struct {
	current atomic.Pointer[knownSet]
}

// knownSet is one compiled exact-value match set: the spellings and
// ordering NewScrubber registers, so a watched value redacts exactly
// like a static one. Immutable once published.
type knownSet struct {
	known        []string
	numericKnown map[string]struct{}
	// originRunes maps each spelling to the rune length of the value it
	// was compiled from: the write guard's floor measures the secret
	// itself, never an escaped or encoded spelling that grew past it.
	originRunes map[string]int
}

// emptyKnownSet is what an untouched set holds.
var emptyKnownSet = &knownSet{numericKnown: map[string]struct{}{}, originRunes: map[string]int{}}

// NewSecretSet returns a set holding values.
func NewSecretSet(values ...string) *SecretSet {
	s := &SecretSet{}
	s.Replace(values)
	return s
}

// Replace swaps the held values for values.
func (s *SecretSet) Replace(values []string) {
	s.current.Store(compileKnown(values))
}

// snapshot is the compiled match set to scrub with right now.
func (s *SecretSet) snapshot() *knownSet {
	if set := s.current.Load(); set != nil {
		return set
	}
	return emptyKnownSet
}

// compileKnown registers every spelling of each value, longest first,
// and the canonical form of every numeric one — the body NewScrubber
// and SecretSet share.
func compileKnown(knownValues []string) *knownSet {
	seen := make(map[string]struct{}, len(knownValues)*3)
	var known []string
	origins := make(map[string]int, len(knownValues)*3)
	add := func(v string, origin int) {
		if v == "" {
			return
		}
		if _, dup := seen[v]; dup {
			// The same spelling can come from two values — a short
			// value's encoded form and a longer literal: the floor
			// must measure the longest origin.
			if origin > origins[v] {
				origins[v] = origin
			}
			return
		}
		seen[v] = struct{}{}
		known = append(known, v)
		origins[v] = origin
	}
	for _, v := range knownValues {
		origin := utf8.RuneCountInString(v)
		add(v, origin)
		add(url.QueryEscape(v), origin)
		add(jsonSpelling(v), origin)
		if user, pass, ok := strings.Cut(v, ":"); ok && user != "" && pass != "" {
			add(base64.StdEncoding.EncodeToString([]byte(user+":"+pass)), origin)
		}
	}
	slices.SortStableFunc(known, func(a, b string) int { return len(b) - len(a) })
	numeric := make(map[string]struct{})
	for _, v := range knownValues {
		if c := canonicalNumber(v); c != "" {
			numeric[c] = struct{}{}
		}
	}
	return &knownSet{known: known, numericKnown: numeric, originRunes: origins}
}

// jsonSpelling is how encoding/json writes v inside a JSON document,
// without the surrounding quotes: `<`, `>` and `&` become `\u003c`,
// `\u003e` and `\u0026`. A flat text field carrying a JSON document
// spells the value this way.
func jsonSpelling(v string) string {
	encoded, err := json.Marshal(v)
	if err != nil || len(encoded) < 2 {
		return ""
	}
	return string(encoded[1 : len(encoded)-1])
}

// mergeKnown folds compiled sets into one longest-first match list, so
// the redaction order spans static values and every watched set.
func mergeKnown(base *knownSet, sets []*knownSet) *knownSet {
	seen := make(map[string]struct{})
	var known []string
	numeric := make(map[string]struct{})
	origins := make(map[string]int)
	add := func(v string, origin int) {
		if v == "" {
			return
		}
		if _, dup := seen[v]; dup {
			// The same spelling can come from two values — a short
			// value's encoded form and a longer literal: the floor
			// must measure the longest origin.
			if origin > origins[v] {
				origins[v] = origin
			}
			return
		}
		seen[v] = struct{}{}
		known = append(known, v)
		origins[v] = origin
	}
	if base != nil {
		for _, v := range base.known {
			add(v, base.originRunes[v])
		}
		for n := range base.numericKnown {
			numeric[n] = struct{}{}
		}
	}
	for _, set := range sets {
		for _, v := range set.known {
			add(v, set.originRunes[v])
		}
		for n := range set.numericKnown {
			numeric[n] = struct{}{}
		}
	}
	slices.SortStableFunc(known, func(a, b string) int { return len(b) - len(a) })
	return &knownSet{known: known, numericKnown: numeric, originRunes: origins}
}
