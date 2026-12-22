package backend

import (
	"context"
)

// StartMemory brings up the saved local runtime in the background.
// Startup never installs: a missing runtime is a diagnosable memory
// failure, not permission to download one.
func (s *RunService) StartMemory(ctx context.Context) {
	if s.memory != nil {
		s.memory.Start(ctx)
	}
	// Delivery runs beside the runtime, not through the disposable
	// run workers: a dropped reply must not drop committed learning.
	if s.memDeliver != nil {
		s.memDeliver.Start(ctx)
	}
}

// CloseMemory terminates the owned runtime tree. Call it before
// CloseTools so teardown order stays explicit.
func (s *RunService) CloseMemory(ctx context.Context) {
	if s.memDeliver != nil {
		s.memDeliver.Close(ctx)
	}
	if s.memory != nil {
		s.memory.Close(ctx)
	}
}
