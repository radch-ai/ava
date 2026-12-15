package security

import (
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

// A watched set is followed: a value installed after the scrubber was
// built redacts on the next scrub, and a rotated-out one stops.
func TestWatchedSetFollowsRotation(t *testing.T) {
	set := NewSecretSet("tok-old")
	s := NewScrubber(nil)
	s.Watch(set)

	out, _ := s.ScrubString("Authorization: Bearer tok-old")
	if strings.Contains(out, "tok-old") {
		t.Fatalf("watched value survived: %q", out)
	}
	set.Replace([]string{"tok-new"})
	out, _ = s.ScrubString("old tok-old new tok-new")
	if !strings.Contains(out, "tok-old") {
		t.Fatalf("rotated-out value still redacted: %q", out)
	}
	if strings.Contains(out, "tok-new") {
		t.Fatalf("rotated-in value survived: %q", out)
	}
}

// A derived scrubber keeps following its watched sets: a value
// rotated out after PlusKnown stops redacting, while the added value
// stays known.
func TestPlusKnownFollowsRotation(t *testing.T) {
	set := NewSecretSet("tok-old")
	parent := NewScrubber(nil)
	parent.Watch(set)
	s := parent.PlusKnown("run-key")

	set.Replace([]string{"tok-new"})
	out, _ := s.ScrubString("old tok-old new tok-new key run-key")
	if !strings.Contains(out, "tok-old") {
		t.Fatalf("rotated-out value still redacted: %q", out)
	}
	if strings.Contains(out, "tok-new") || strings.Contains(out, "run-key") {
		t.Fatalf("current values survived: %q", out)
	}
}

// A longer watched token must redact before a shorter static value
// inside it can split it: static values and watched sets share one
// longest-first match list.
func TestStaticAndWatchedValuesShareOneRedactionOrder(t *testing.T) {
	s := NewScrubber([]string{"1"})
	set := NewSecretSet("tok-1")
	s.Watch(set)

	out, _ := s.ScrubString("Authorization: Bearer tok-1")
	if strings.Contains(out, "tok") {
		t.Fatalf("a short static value split the watched token: %q", out)
	}
	// A rotation still lands through the merged view.
	set.Replace([]string{"tok-2"})
	out, _ = s.ScrubString("Bearer tok-2")
	if strings.Contains(out, "tok") {
		t.Fatalf("the rotated value was not redacted: %q", out)
	}
}

// A rotation racing scrubs is never left behind: each Replace publishes
// one immutable snapshot, so the final value always redacts after the
// writer stops (run under -race).
func TestWatchedSetRotationRaceKeepsRedacting(t *testing.T) {
	set := NewSecretSet("tok-0")
	s := NewScrubber(nil)
	s.Watch(set)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			set.Replace([]string{"tok-" + strconv.Itoa(i)})
		}
	}()
	for {
		select {
		case <-done:
			set.Replace([]string{"tok-final"})
			out, _ := s.ScrubString("Bearer tok-final")
			if strings.Contains(out, "tok-final") {
				t.Fatalf("final rotated value survived: %q", out)
			}
			return
		default:
			set.Replace([]string{"tok-mid"})
			s.ScrubString("Bearer tok-mid")
		}
	}
}

// A watched value redacts in every spelling a static known value takes
// — longest first, URL-encoded, escaped inside JSON — and reaches the
// structured findings walk, numeric spellings included.
func TestWatchedSetSpellingsAndFindings(t *testing.T) {
	set := NewSecretSet("abcdef", "abcdef123456")
	s := NewScrubber(nil)
	s.Watch(set)

	if out, _ := s.ScrubString("token=abcdef123456"); out != "token="+marker(KnownKind) {
		t.Fatalf("longest watched value not redacted whole: %q", out)
	}
	raw := "a b/c"
	set.Replace([]string{raw})
	escaped := url.QueryEscape(raw)
	if out, _ := s.ScrubString("x=" + escaped); strings.Contains(out, escaped) {
		t.Fatalf("url-encoded watched value survived: %q", out)
	}
	set.Replace([]string{"canary", "12345"})
	out, findings, ok := s.ScrubJSON(`{"s":"c\u0061nary","n":1.2345e4}`)
	if !ok || strings.Contains(out, "canary") || len(findings) == 0 {
		t.Fatalf("structured scrub = %q, %v, %v; want the escaped value redacted", out, findings, ok)
	}
	var value any
	if err := json.Unmarshal([]byte(`{"n": 1.2345e4, "s": "12345"}`), &value); err != nil {
		t.Fatal(err)
	}
	if findings := s.ScrubFindingsIn(value); len(findings) == 0 {
		t.Fatal("numeric watched value not reported in the findings walk")
	}
}
