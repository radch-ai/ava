package backend

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcpserver"
	"github.com/radch-ai/ava/backend/internal/memories"
	mem "github.com/radch-ai/ava/backend/internal/memory"
	"github.com/radch-ai/ava/backend/internal/modelcatalog"
	"github.com/radch-ai/ava/backend/internal/supervisor"
	"github.com/radch-ai/ava/backend/internal/tooladmission"
	"github.com/radch-ai/ava/backend/internal/tools"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// RunService serves the gateway's per-run needs: model resolution,
// agent config reads, tool permissions, thread persistence, thread
// lifecycle, and the durable conversation lifecycle journal. New builds
// the one instance at boot, over the same queries and vault store the
// routes use.
type RunService struct {
	queries    *db.Queries
	sqlDB      *sql.DB
	vaultStore *vault.Store
	registry   *tools.Registry
	logger     zerolog.Logger
	admitter   *tooladmission.Admitter
	// grants resolves the managed OAuth grants of oauth-mode server
	// rows; backend.New shares the same store with the MCP routes.
	grants mcpserver.GrantResolver
	// catalog is the middle tier of context-window resolution: the
	// provider's stored models.dev document. nil knows nothing.
	catalog *modelcatalog.Store
	// stopPrune ends the audit retention ticker on shutdown.
	stopPrune func()
	// supervisor owns every ava-owned child process; the binary closes it
	// on shutdown.
	supervisor *supervisor.Manager
	// memory owns the plugin's saved configuration and any local
	// Hindsight child this process started.
	memory *mem.Manager
	// memSvc is the scoped conversation-memory surface; memDeliver owns
	// the durable delivery queue and its one background loop.
	memSvc     *memories.Service
	memDeliver *memories.Deliverer

	// Journal writer state — see item_journal.go. The mutex serializes
	// message batches, item transitions, thread switches, and retention,
	// and owns the monotonic timestamp counter.
	persistMu       sync.Mutex
	lastPersistedMs int64
	// historyID is this database's lifecycle-history identity, read once
	// at boot: it stamps every cursor, and a cursor minted by another
	// database cannot resume here.
	historyID string
	// appendCounts counts events appended per agent since the last
	// retention pass; guarded by persistMu.
	appendCounts map[string]int
}

// catalogRefreshTimeout bounds one background catalog refresh pass:
// the map download, the index and each configured provider's document.
const catalogRefreshTimeout = 5 * time.Minute

// refreshCatalog schedules the catalog refresh a miss triggers: one
// background pass, at most once per refreshInterval, that Ensures every
// provider row's documents. The pass runs in a goroutine and is never
// waited on.
func (s *RunService) refreshCatalog() {
	if s.catalog == nil || !s.catalog.Due() {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), catalogRefreshTimeout)
		defer cancel()
		rows, err := s.queries.ListProviders(ctx)
		if err != nil {
			s.logger.Warn().Err(err).Msg("model catalog refresh: list providers failed")
			return
		}
		for _, row := range rows {
			if err := s.catalog.Ensure(ctx, row.BaseUrl); err != nil {
				s.logger.Warn().Err(err).Str("provider", row.ID).Msg("model catalog refresh failed")
			}
		}
	}()
}
