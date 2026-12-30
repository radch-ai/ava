package modelcatalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

// document is one models.dev provider document (experimental/v2.0
// providers/{id}.json), read for the fields resolution and the picker
// use. The file on disk keeps the fetched bytes verbatim; this is only
// the decoded view.
type document struct {
	ID     string           `json:"id"`
	Models map[string]model `json:"models"`
}

// model is one entry of a provider document: its kind, its limits and
// the per-endpoint URLs that claim it.
type model struct {
	Type  string `json:"type"`
	Limit struct {
		Context *int `json:"context"`
		Output  *int `json:"output"`
	} `json:"limit"`
	API map[string]struct {
		BaseURL string `json:"base_url"`
	} `json:"api"`
}

// decodeDocument parses a provider document and checks the two
// invariants storage relies on: the id matches the requested provider,
// and the document carries at least one model (an empty body is schema
// drift, not a provider).
func decodeDocument(id string, body []byte) (*document, error) {
	var doc document
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("decode provider document %q: %w", id, err)
	}
	if doc.ID != id {
		return nil, fmt.Errorf("provider document id %q does not match %q", doc.ID, id)
	}
	if len(doc.Models) == 0 {
		return nil, errors.New("provider document carries no models")
	}
	return &doc, nil
}

// limits answers the limits the document states for one model id.
// false means the document does not list the model; a listed model
// with an absent or invalid value still answers ok with a zero field.
func (d *document) limits(id string) (Limits, bool) {
	m, ok := d.Models[id]
	if !ok {
		return Limits{}, false
	}
	return Limits{
		Context: validLimit(m.Limit.Context),
		Output:  validLimit(m.Limit.Output),
	}, true
}

// chatModels lists the document's chat models, sorted by id — the
// picker's filter: documents also carry image, video, transcription
// and embedding models.
func (d *document) chatModels() []string {
	ids := make([]string, 0, len(d.Models))
	for id, m := range d.Models {
		if m.Type == "chat" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// Documents is the claimant documents for one configured provider base
// URL, ordered by provider id ascending. A nil view knows nothing.
type Documents struct {
	docs []*document
}

// Limits answers the first claimant document that states the model id.
func (d *Documents) Limits(id string) (Limits, bool) {
	if d == nil || id == "" {
		return Limits{}, false
	}
	for _, doc := range d.docs {
		if limits, ok := doc.limits(id); ok {
			return limits, true
		}
	}
	return Limits{}, false
}

// ChatModels answers the picker list: the claimant document with the
// most chat models, the lower provider id on a tie. false means no
// claimant document is stored.
func (d *Documents) ChatModels() ([]string, bool) {
	if d == nil || len(d.docs) == 0 {
		return nil, false
	}
	best := d.docs[0].chatModels()
	for _, doc := range d.docs[1:] {
		if ids := doc.chatModels(); len(ids) > len(best) {
			best = ids
		}
	}
	return best, true
}

// Found reports whether at least one claimant document is stored.
func (d *Documents) Found() bool {
	return d != nil && len(d.docs) > 0
}
