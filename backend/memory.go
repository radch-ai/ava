package backend

import (
	"context"
)

// StartMemory brings up the saved local runtime in the background.
// Startup never installs: a missing runtime is a diagnosable memory
// failure, not permission to download one.
func (s *TurnService) StartMemory(ctx context.Context) {
	if s.memory != nil {
		s.memory.Start(ctx)
	}
}

// CloseMemory terminates the owned runtime tree. Call it before
// CloseTools so teardown order stays explicit.
func (s *TurnService) CloseMemory(ctx context.Context) {
	if s.memory != nil {
		s.memory.Close(ctx)
	}
}
