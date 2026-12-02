package security

import (
	"encoding/base64"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
)

// SecretSet is a live registry of exact secret values a Scrubber can
// watch. Managed OAuth grants rotate while the clients and turns built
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
}

// emptyKnownSet is what an untouched set holds.
var emptyKnownSet = &knownSet{numericKnown: map[string]struct{}{}}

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
	add := func(v string) {
		if v == "" {
			return
		}
		if _, dup := seen[v]; dup {
			return
		}
		seen[v] = struct{}{}
		known = append(known, v)
	}
	for _, v := range knownValues {
		add(v)
		add(url.QueryEscape(v))
		if user, pass, ok := strings.Cut(v, ":"); ok && user != "" && pass != "" {
			add(base64.StdEncoding.EncodeToString([]byte(user + ":" + pass)))
		}
	}
	slices.SortStableFunc(known, func(a, b string) int { return len(b) - len(a) })
	numeric := make(map[string]struct{})
	for _, v := range knownValues {
		if c := canonicalNumber(v); c != "" {
			numeric[c] = struct{}{}
		}
	}
	return &knownSet{known: known, numericKnown: numeric}
}

// mergeKnown folds compiled sets into one longest-first match list, so
// the redaction order spans static values and every watched set.
func mergeKnown(base *knownSet, sets []*knownSet) *knownSet {
	seen := make(map[string]struct{})
	var known []string
	numeric := make(map[string]struct{})
	add := func(v string) {
		if v == "" {
			return
		}
		if _, dup := seen[v]; dup {
			return
		}
		seen[v] = struct{}{}
		known = append(known, v)
	}
	if base != nil {
		for _, v := range base.known {
			add(v)
		}
		for n := range base.numericKnown {
			numeric[n] = struct{}{}
		}
	}
	for _, set := range sets {
		for _, v := range set.known {
			add(v)
		}
		for n := range set.numericKnown {
			numeric[n] = struct{}{}
		}
	}
	slices.SortStableFunc(known, func(a, b string) int { return len(b) - len(a) })
	return &knownSet{known: known, numericKnown: numeric}
}
