package backend

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/mcpserver"
	"github.com/radch-ai/ava/backend/internal/security"
	"github.com/radch-ai/ava/backend/internal/supervisor"
	"github.com/radch-ai/ava/backend/internal/tooladmission"
)

// AgentTools answers a lane's per-run tool set: the effective ids —
// global switches, per-agent opt-outs and MCP gates applied — matched
// against the registry's executables, each wrapped in the admission
// chain, with the internal read_tool_output always beside them. An
// error fails the run; the bound seam never resolves to zero tools.
// memoryEnabled is the lane's assembly-time decision: false registers
// no memory tools and reads no memory setup; true registers them
// unconditionally — an enabled mode keeps its tools even when the live
// recall is unavailable.
//
// RunTools answers a run's tool set for either owner kind — an agent
// (AgentTools) or a subagent configuration (SubagentTools): the
// effective ids, global switches, opt-outs and MCP gates applied,
// matched against the registry's executables, each wrapped in the
// admission chain, with the internal read_tool_output beside an
// agent's set, so it never resolves to zero tools. An error fails the
// run. RunTools carries the whole resolution: the admitted invokables,
// each tool's metadata, and the scrubber for every observable copy of
// the run's traffic (the owner's servers' known values plus the
// pattern battery). One resolution pass per run — the gateway never
// re-reads metadata or credentials.
type RunTools struct {
	Impls    []tool.InvokableTool
	Infos    []*schema.ToolInfo
	Scrubber *Scrubber
	Servers  []RunServer
}

// RunServer is one server contributing tools to the run, in the order
// its first tool resolved: the row's id, its stored name, the stored
// tool prefix its advertised names carry, and the instructions it
// published at discovery. Built-in tools have no server and never enter
// this list.
type RunServer struct {
	ID           string
	Name         string
	Prefix       string
	Instructions string
}

// Scrubber is the secret scrubber re-exported for the public surface:
// RunTools.Scrubber's type, so the gateway can name it without
// reaching into the backend's internals.
type Scrubber = tooladmission.Scrubber

// resolvedTool is one effective catalog row before admission: enough to
// find its executable and its server's connection.
type resolvedTool struct {
	ID       string
	ServerID sql.NullString
}

// AgentTools answers an agent's per-run tool set.
func (s *RunService) AgentTools(ctx context.Context, agentID, trigger string, memoryEnabled bool) (RunTools, error) {
	detailed, err := s.queries.ResolveAgentToolsDetailed(ctx, agentID)
	if err != nil {
		return RunTools{}, fmt.Errorf("resolve tools for %q: %w", agentID, err)
	}
	rows := make([]resolvedTool, len(detailed))
	for i, row := range detailed {
		rows[i] = resolvedTool{ID: row.ID, ServerID: row.ServerID}
	}
	return s.resolveTools(ctx, agentID, rows, func(catalogID string) tooladmission.Options {
		return tooladmission.Options{AgentID: agentID, CatalogID: catalogID}
	}, &readToolOutputTool{svc: s, agentID: agentID}, trigger, memoryEnabled)
}

// SubagentTools answers a subagent configuration's tool set: the same
// resolution under the subagent owner — its own opt-outs and MCP
// gates, and admission keyed to the subagent (audit and revocation
// never reach a same-named agent). No caller's settings are read,
// inherited, or combined here. The internal read_tool_output has no
// producer on a task's thread (only an agent's thread is ever shaken),
// so a child set advertises no restore path.
func (s *RunService) SubagentTools(ctx context.Context, subagentID string) (RunTools, error) {
	detailed, err := s.queries.ResolveSubagentToolsDetailed(ctx, subagentID)
	if err != nil {
		return RunTools{}, fmt.Errorf("resolve tools for subagent %q: %w", subagentID, err)
	}
	rows := make([]resolvedTool, len(detailed))
	for i, row := range detailed {
		rows[i] = resolvedTool{ID: row.ID, ServerID: row.ServerID}
	}
	return s.resolveTools(ctx, "", rows, func(catalogID string) tooladmission.Options {
		return tooladmission.Options{SubagentID: subagentID, CatalogID: catalogID}
	}, nil, "", false)
}

// resolveTools assembles a run's tool set from effective rows: the
// registry's executables wrapped in the admission chain (newOptions
// binds each to its settings owner), the optional internal read tool
// beside them, and one scrubber for every observable copy. A resolved
// row without an executable is an intersection miss, not a failure: the
// registry returns what it can actually run.
func (s *RunService) resolveTools(ctx context.Context, agentID string, rows []resolvedTool,
	newOptions func(catalogID string) tooladmission.Options, internal *readToolOutputTool,
	trigger string, memoryEnabled bool) (RunTools, error) {
	impls := make([]tool.InvokableTool, 0, len(rows)+1)
	infos := make([]*schema.ToolInfo, 0, len(rows)+1)
	// read_tool_output is internal, never catalog-managed: for an agent
	// it rides beside the effective ids so a shaken context always keeps
	// its restore path, even when the catalog resolves nothing. Its
	// scrubber is set once the run's known values are collected below.
	if internal != nil {
		impls = append(impls, internal)
		infos = append(infos, readToolOutputInfo)
	}

	// Conversation memory is internal too: registered only while the
	// lane's assembly lookup says memory is enabled, never a catalog
	// row, and bound to the trusted trigger the invocation supplied.
	if memoryEnabled && s.memSvc != nil {
		tk := memoryToolkit{svc: s.memSvc, deliver: s.memDeliver}
		for _, entry := range memoryToolEntries(tk, agentID, trigger) {
			impls = append(impls, entry.impl)
			infos = append(infos, entry.info)
		}
	}
	// One credential read per server per run: the scrubber's known
	// values and the call deadline both come from the row.
	metas := make(map[string]serverMeta)
	forms := make(map[string][]string)
	sets := make(map[string]*security.SecretSet)
	serversSeen := make(map[string]bool)
	var servers []RunServer
	var values []string
	var watched []*security.SecretSet
	for _, row := range rows {
		impl, ok := s.registry.Invokable(row.ID)
		if !ok {
			continue
		}
		info, err := impl.Info(ctx)
		if err != nil {
			return RunTools{}, fmt.Errorf("tool metadata for %q: %w", row.ID, err)
		}
		opts := newOptions(row.ID)
		if row.ServerID.Valid && row.ServerID.String != "" {
			serverID := row.ServerID.String
			meta, err := s.serverMeta(ctx, serverID, metas)
			if err != nil {
				return RunTools{}, err
			}
			// The model-facing name is built per run from the stored
			// prefix — a rename reaches the next prompt — on a copy, so
			// the registry's cached metadata keeps its remote identity.
			_, remote, _ := strings.Cut(row.ID, ":")
			renamed := *info
			renamed.Name = mcp.ToolName(meta.prefix, remote)
			info = &renamed
			opts.ServerID = serverID
			opts.Timeout = tooladmission.ResolveTimeout(meta.cfg.Timeout)
			known, seen := forms[serverID]
			if !seen {
				known = meta.cfg.KnownSecrets()
				forms[serverID] = known
				values = append(values, known...)
			}
			if _, seen := sets[serverID]; !seen {
				sets[serverID] = meta.cfg.TokenSecrets
				watched = append(watched, meta.cfg.TokenSecrets)
			}
			if !serversSeen[serverID] {
				serversSeen[serverID] = true
				servers = append(servers, RunServer{
					ID:           serverID,
					Name:         meta.name,
					Prefix:       meta.prefix,
					Instructions: meta.instructions,
				})
			}
			opts.SecretSets = []*security.SecretSet{meta.cfg.TokenSecrets}
			opts.KnownSecrets = known
		}
		infos = append(infos, info)
		impls = append(impls, s.admitter.Wrap(impl, info, opts))
	}
	scrubber := security.NewScrubber(values)
	scrubber.Watch(watched...)
	if internal != nil {
		internal.scrub = scrubber
	}
	return RunTools{Impls: impls, Infos: infos, Scrubber: scrubber, Servers: servers}, nil
}

// serverMeta is one server's per-run connection facts: the config the
// manager dials, the stored name, the stored tool prefix, and the
// instructions it published. Only
// successes are memoized — a resolution failure is re-attempted and
// surfaced per tool, never replayed from the cache.
type serverMeta struct {
	cfg          mcp.ServerConfig
	name         string
	prefix       string
	instructions string
}

func (s *RunService) serverMeta(ctx context.Context, serverID string, cache map[string]serverMeta) (serverMeta, error) {
	if cached, ok := cache[serverID]; ok {
		return cached, nil
	}
	row, err := s.queries.GetMcpServer(ctx, serverID)
	if err != nil {
		return serverMeta{}, fmt.Errorf("read mcp server %q: %w", serverID, err)
	}
	cfg, err := mcpserver.Config(ctx, row, s.vaultStore, s.grants)
	if err != nil {
		return serverMeta{}, fmt.Errorf("resolve mcp server %q: %w", serverID, err)
	}
	meta := serverMeta{cfg: cfg, name: row.Name, prefix: row.ToolPrefix, instructions: row.Instructions}
	cache[serverID] = meta
	return meta, nil
}

// CancelServerTools cancels every in-flight call against one server: the
// revocation path the API triggers when a server is disabled or deleted.
// Cancellation is best-effort; the remote outcome stays unknown.
func (s *RunService) CancelServerTools(serverID string) int {
	return s.admitter.Registry().CancelServer(serverID)
}

// CancelToolCalls cancels the in-flight calls for one catalog tool — the
// global-disable path.
func (s *RunService) CancelToolCalls(serverID, toolID string) int {
	return s.admitter.Registry().CancelTool(serverID, toolID)
}

// CancelAgentServerTools cancels one agent's in-flight calls against one
// server: an agent-local withdrawal must not touch another agent.
// A serverID of "" matches builtins, which have no server row.
func (s *RunService) CancelAgentServerTools(agentID, serverID string) int {
	return s.admitter.Registry().CancelAgentServer(agentID, serverID)
}

// CancelAgentToolCalls cancels one agent's in-flight calls for one
// catalog tool.
func (s *RunService) CancelAgentToolCalls(agentID, serverID, toolID string) int {
	return s.admitter.Registry().CancelAgentTool(agentID, serverID, toolID)
}

// CancelSubagentServerTools cancels one subagent's in-flight calls
// against one server: a subagent-local withdrawal must not touch an
// agent with the same textual id. A serverID of "" matches builtins.
func (s *RunService) CancelSubagentServerTools(subagentID, serverID string) int {
	return s.admitter.Registry().CancelSubagentServer(subagentID, serverID)
}

// CancelSubagentToolCalls cancels one subagent's in-flight calls for
// one catalog tool.
func (s *RunService) CancelSubagentToolCalls(subagentID, serverID, toolID string) int {
	return s.admitter.Registry().CancelSubagentTool(subagentID, serverID, toolID)
}

// CloseTools tears down the MCP client manager, the audit retention
// ticker and the catalog refresh loop on shutdown.
func (s *RunService) CloseTools() {
	if s.stopCatalog != nil {
		s.stopCatalog()
		s.stopCatalog = nil
	}
	if s.stopPrune != nil {
		s.stopPrune()
		s.stopPrune = nil
	}
	if s.supervisor != nil {
		// Units first: a watcher that saw its client die would respawn the
		// server. Every unit left at this point is an MCP unit —
		// CloseMemory already removed the memory one.
		ctx, cancel := context.WithTimeout(context.Background(), supervisor.DefaultStopTimeout)
		_ = s.supervisor.Close(ctx)
		cancel()
	}
	s.registry.MCP().CloseAll()
}

// syncToolCatalog upserts the registered built-ins at boot: missing
// entries are created with their defaults, code-owned metadata is
// refreshed, and saved global switches are never overwritten.
func syncToolCatalog(queries *db.Queries, builtinTools []apitypes.Tool) error {
	ctx := context.Background()
	for _, t := range builtinTools {
		if err := queries.UpsertTool(ctx, db.UpsertToolParams{
			ID:          t.ID,
			Name:        t.Name,
			Description: t.Description,
		}); err != nil {
			return fmt.Errorf("sync tool %q: %w", t.ID, err)
		}
	}
	return nil
}
