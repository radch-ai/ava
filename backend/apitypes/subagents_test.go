package apitypes

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/radch-ai/ava/backend/internal/db"
)

// The sqlc rows the list endpoint returns serialize byte-identically
// to the wire identity — the response is built from rows as-is.
func TestGetSubagentsRowMatchesIdentity(t *testing.T) {
	rows := []db.GetSubagentsRow{
		{ID: "scribe", Name: "Scribe", Icon: "pencil"},
		{ID: "librarian", Name: "Librarian", Icon: "globe"},
	}
	identities := make([]SubagentIdentity, len(rows))
	for i, row := range rows {
		// Compiles only while both structs stay field-for-field
		// identical; the marshal below pins the json tags.
		identities[i] = SubagentIdentity(row)
	}
	rowsJSON, err := json.Marshal(GetSubagentsResponse{Subagents: rows})
	if err != nil {
		t.Fatalf("marshal rows response: %v", err)
	}
	identitiesJSON, err := json.Marshal(struct {
		Subagents []SubagentIdentity `json:"subagents"`
	}{Subagents: identities})
	if err != nil {
		t.Fatalf("marshal identities response: %v", err)
	}
	if !bytes.Equal(rowsJSON, identitiesJSON) {
		t.Errorf("rows body = %s, identities body = %s", rowsJSON, identitiesJSON)
	}
	want := `{"subagents":[{"id":"scribe","name":"Scribe","icon":"pencil"},{"id":"librarian","name":"Librarian","icon":"globe"}]}`
	if string(rowsJSON) != want {
		t.Errorf("body = %s, want %s", rowsJSON, want)
	}
}
