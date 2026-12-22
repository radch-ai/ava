package backend

import (
	"context"

	"github.com/radch-ai/ava/backend/internal/db"
)

// ErrItemNotAccepted exposes the item-not-accepted sentinel so external
// backend tests can assert error wrapping without changing the
// production API.
var ErrItemNotAccepted = errItemNotAccepted

// HandOverSubagentTaskRuns is test-only: production hand-over rides the
// parent delivery transaction, while backend fixtures that prepare an
// already-ended run still need a standalone hand-over.
func (s *RunService) HandOverSubagentTaskRuns(ctx context.Context, tasks []SubagentTask) error {
	return s.taskTx(ctx, "hand over subagent task runs", func(qtx *db.Queries, _ int64) error {
		return handOverTaskRuns(ctx, qtx, tasks)
	})
}
