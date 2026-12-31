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
		id      string
		context int
		output  int
	}{
		{"ok", 200000, 64000},
		{"big", 0, 0},
		{"zero", 0, 0},
		{"null", 0, 4096},
		{"missing", 0, 0},
	} {
		if got := doc.context(tc.id); got != tc.context {
			t.Errorf("context(%q) = %d, want %d", tc.id, got, tc.context)
		}
		if got := doc.output(tc.id); got != tc.output {
			t.Errorf("output(%q) = %d, want %d", tc.id, got, tc.output)
		}
	}
}
