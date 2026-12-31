package modelcatalog

import (
	"slices"
	"testing"
)

func TestURLMapClaimantsMatchByBaseURL(t *testing.T) {
	m := &urlMap{URLs: map[string][]string{
		"https://h/api/v4": {"a"},
		"https://h/api":    {"b"},
	}}
	for _, tc := range []struct {
		raw  string
		want []string
	}{
		{"https://h/api/v4", []string{"a"}},
		{"https://h/api/v4/", []string{"a"}},
		{"https://H/api", []string{"b"}},
		{"https://h/api/other", []string{"b"}},
		{"https://user:pw@h/api/v4?x=1", []string{"a"}},
		{"https://h/other", nil},
		{"", nil},
		{"not a url", nil},
		{"ftp://h/api", nil},
	} {
		if got := m.claimants(tc.raw); !slices.Equal(got, tc.want) {
			t.Errorf("claimants(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
	// Two keys of equal length (only possible in a hand-edited file)
	// resolve to the lower key deterministically.
	tied := &urlMap{URLs: map[string][]string{
		"https://h/api": {"b"},
		"https://H/api": {"a"},
	}}
	if got := tied.claimants("https://h/api"); !slices.Equal(got, []string{"a"}) {
		t.Errorf("equal-length claimants = %v, want [a] (the lower key)", got)
	}
}
