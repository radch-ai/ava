package modelcatalog

import (
	"strconv"
	"testing"

	"github.com/radch-ai/ava/backend/apitypes"
)

func TestDecodeDocumentRejectsBadBodies(t *testing.T) {
	for _, body := range []string{
		`not json`,
		`{"id":"other","models":{"m":{}}}`,
		`{"id":"p","models":{}}`,
	} {
		if _, err := decodeDocument("p", []byte(body)); err == nil {
			t.Errorf("decodeDocument(%s) = nil error, want error", body)
		}
	}
}

func TestDocumentLimitsDropInvalidValues(t *testing.T) {
	big := strconv.Itoa(apitypes.MaxModelContextWindow + 1)
	doc, err := decodeDocument("p", []byte(`{
		"id": "p",
		"models": {
			"ok": {"limit": {"context": 200000, "output": 64000}},
			"big": {"limit": {"context": `+big+`}},
			"zero": {"limit": {"context": 0}},
			"null": {"limit": {"context": null, "output": 4096}}
		}
	}`))
	if err != nil {
		t.Fatalf("decodeDocument: %v", err)
	}
	for _, tc := range []struct {
		id   string
		want Limits
	}{
		{"ok", Limits{Context: 200000, Output: 64000}},
		{"big", Limits{}},
		{"zero", Limits{}},
		{"null", Limits{Output: 4096}},
	} {
		got, ok := doc.limits(tc.id)
		if !ok || got != tc.want {
			t.Errorf("limits(%q) = (%+v, %v), want (%+v, true)", tc.id, got, ok, tc.want)
		}
	}
	if _, ok := doc.limits("missing"); ok {
		t.Error("limits(missing) = ok, want false")
	}
}

func TestDocumentChatModelsAreSortedAndTypedOnly(t *testing.T) {
	doc, err := decodeDocument("p", []byte(`{
		"id": "p",
		"models": {
			"b": {"type": "chat"},
			"a": {"type": "chat"},
			"v": {"type": "image"},
			"e": {"type": "embedding"}
		}
	}`))
	if err != nil {
		t.Fatalf("decodeDocument: %v", err)
	}
	got := doc.chatModels()
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("chatModels = %v, want [a b]", got)
	}
}
