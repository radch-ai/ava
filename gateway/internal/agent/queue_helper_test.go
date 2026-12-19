package agent

// Test-only admission: the queue's durable half is the backend journal,
// so these unit tests pass an accept callback that writes nothing.

import (
	"context"

	"github.com/google/uuid"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
)

func testAdmitID(s *agentState, itemID, content string, model *apitypes.ModelEntry, kind string) (*queuedItem, error) {
	return s.admit(itemID, content, model, kind,
		func(context.Context) (*backend.JournalBatch, error) { return nil, nil })
}

func testAdmit(s *agentState, content string, model *apitypes.ModelEntry, kind string) (*queuedItem, error) {
	return testAdmitID(s, "item-"+uuid.NewString(), content, model, kind)
}
