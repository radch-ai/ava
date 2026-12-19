package mcpserver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"time"

	"github.com/rs/zerolog"
	"github.com/thejerf/suture/v4"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// StdioStopTimeout lets a cancelled watcher finish one in-flight
// Discover dial before returning.
const StdioStopTimeout = 15 * time.Second

// StdioStopWait bounds an API handler's wait for a watcher unit to stop.
const StdioStopWait = mcp.DiscoveryTimeout

// StdioKey is one stdio server's watcher key in the supervisor.
func StdioKey(id string) string { return "mcp:" + id }

// errStdioExited marks a watched stdio server that exited while nobody
// replaced it: the supervisor restarts the unit and re-dials.
var errStdioExited = errors.New("mcp stdio server exited")

// permanent reports a failure the user must fix: retrying cannot change
// its answer.
func permanent(err error) bool {
	var catalog *mcp.CatalogError
	var config *mcp.ConfigError
	return errors.As(err, &catalog) || errors.As(err, &config) ||
		errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrPermission)
}

// StdioService watches one stdio MCP server: it dials the server when
// no live client exists, republishes the listing, and re-dials when the
// child exits. Transport and catalog rules stay in Discover; this
// service only decides when to call it and whether a failure is
// permanent.
type StdioService struct {
	id         string
	sqlDB      *sql.DB
	queries    *db.Queries
	manager    *mcp.Manager
	vaultStore *vault.Store
	log        zerolog.Logger
	grants     GrantResolver
	discover   func(context.Context, db.McpServer) ([]mcp.ListedTool, error)
}

// NewStdioService builds the watcher for one stdio server row.
func NewStdioService(id string, sqlDB *sql.DB, queries *db.Queries, manager *mcp.Manager, vaultStore *vault.Store, logger zerolog.Logger, grants GrantResolver) *StdioService {
	s := &StdioService{
		id: id, sqlDB: sqlDB, queries: queries, manager: manager, vaultStore: vaultStore, log: logger, grants: grants,
	}
	s.discover = func(ctx context.Context, row db.McpServer) ([]mcp.ListedTool, error) {
		return Discover(ctx, s.sqlDB, s.queries, s.manager, s.vaultStore, s.log, row, s.grants)
	}
	return s
}

func (s *StdioService) String() string { return StdioKey(s.id) }

func (s *StdioService) StopTimeout() time.Duration { return StdioStopTimeout }

// Serve watches one enabled stdio row: ensure a live client exists,
// then wait for the child to exit or the unit to stop. A row that is no
// longer enabled or stdio retires the unit; a permanent failure stops
// it with diagnostics until an edit or refresh re-arms it.
func (s *StdioService) Serve(ctx context.Context) error {
	for ctx.Err() == nil {
		row, err := s.queries.GetMcpServer(ctx, s.id)
		if errors.Is(err, sql.ErrNoRows) {
			return suture.ErrDoNotRestart
		}
		if err != nil {
			return err
		}
		if row.Enabled == 0 || row.Transport != mcp.TransportStdio {
			return suture.ErrDoNotRestart
		}
		client, ok := s.manager.Get(s.id)
		if !ok || !client.Alive() {
			dctx, cancel := context.WithTimeout(ctx, mcp.DiscoveryTimeout)
			_, err := s.discover(dctx, row) // re-dials, republishes the listing, records diagnostics
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				if permanent(err) {
					s.log.Warn().Str("server", s.id).Err(err).Msg("mcp stdio supervision stopped: the server needs a fix")
					return suture.ErrDoNotRestart
				}
				return err // suture retries with backoff
			}
			if client, ok = s.manager.Get(s.id); !ok {
				return fmt.Errorf("mcp server %s: discovery left no client", s.id)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-client.Done():
		}
		if ctx.Err() != nil {
			return nil
		}
		if cur, ok := s.manager.Get(s.id); ok && cur != client && cur.Alive() {
			continue // replaced by a refresh or edit
		}
		return fmt.Errorf("%w: mcp server %s", errStdioExited, s.id)
	}
	return nil
}
