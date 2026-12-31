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

// context answers the usable context window the document states for
// one model id; 0 means the document does not list the model or states
// no usable value.
func (d *document) context(id string) int {
	m, ok := d.Models[id]
	if !ok {
		return 0
	}
	return validLimit(m.Limit.Context)
}

// output answers the usable output cap the document states for one
// model id; 0 means the document does not list the model or states no
// usable value.
func (d *document) output(id string) int {
	m, ok := d.Models[id]
	if !ok {
		return 0
	}
	return validLimit(m.Limit.Output)
}

// isChat reports whether the document lists id as a chat model.
func (d *document) isChat(id string) bool {
	m, ok := d.Models[id]
	return ok && m.Type == "chat"
}

// Documents is the claimant documents for one configured provider base
// URL, ordered by provider id ascending. A nil view knows nothing.
// Limits resolve per field: the first claimant document that states a
// usable value for that field wins.
type Documents struct {
	docs []*document
}

// Context answers the context window: the first claimant document that
// states a usable value for id; 0 means none does.
func (d *Documents) Context(id string) int {
	if d == nil || id == "" {
		return 0
	}
	for _, doc := range d.docs {
		if c := doc.context(id); c > 0 {
			return c
		}
	}
	return 0
}

// Output answers the output cap: the first claimant document that
// states a usable value for id; 0 means none does.
func (d *Documents) Output(id string) int {
	if d == nil || id == "" {
		return 0
	}
	for _, doc := range d.docs {
		if o := doc.output(id); o > 0 {
			return o
		}
	}
	return 0
}

// ChatModels answers the picker list: the chat model ids present in
// every stored claimant document, sorted ascending. An empty answer
// means no catalog answer: nothing is stored, or the stored documents
// share no chat model.
func (d *Documents) ChatModels() []string {
	if d == nil || len(d.docs) == 0 {
		return nil
	}
	first := d.docs[0]
	out := make([]string, 0, len(first.Models))
	for id := range first.Models {
		if !first.isChat(id) {
			continue
		}
		shared := true
		for _, doc := range d.docs[1:] {
			if !doc.isChat(id) {
				shared = false
				break
			}
		}
		if shared {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// Found reports whether at least one claimant document is stored. It is
// the storage probe: a stored document may still answer no models and no
// limits.
func (d *Documents) Found() bool {
	return d != nil && len(d.docs) > 0
}
