package agent

// Prep under the claim: once an entry is claimed (preparing), it
// resolves its model, loads the active thread, checks the protocol,
// measures the projected request, and runs compaction or shake when
// their thresholds are crossed — all on the claimed run's context. Its
// only durable effects are on the thread, never on the prompt. A stop
// or send-now cancels the prep; the entry is marked queued again and
// re-preps on whatever thread the committed effects left behind.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/gateway/wstypes"
	"github.com/radch-ai/ava/utils"
)

const (
	// prePromptCompactThreshold is the whole-context share of the
	// resolved window at which the compaction core runs
	// unconditionally, with no preceding shake.
	prePromptCompactThreshold = 70 // percent of the resolved window
	// prePromptShakeToolThreshold is the tool-mass share of the
	// resolved window above which the durable shake runs — but only
	// below the compact threshold.
	prePromptShakeToolThreshold = 25 // percent of the resolved window
	// perMessageOverheadTokens is the fixed framing allowance each
	// projected message adds to the whole estimate, absorbing
	// role/structure overhead across wire shapes.
	perMessageOverheadTokens = 8
)

// preparedPrompt carries the single read and resolutions prep produced
// for the run to consume: the loaded thread (binding plus pre-prompt
// messages, post-rotation or post-shake when either ran — the incoming
// prompt is NOT among them), the resolved model, persona instruction,
// and tool set.
type preparedPrompt struct {
	thread      backend.AgentThread
	cfg         backend.ResolvedModel
	instruction string
	tools       backend.RunTools
	// memoryEnabled and memoryReady are prep's one memory decision;
	// the run uses both for recall and tool registration.
	memoryEnabled bool
	memoryReady   bool
	// subagents is the run's subagent entries (nil when none); the
	// run binds them to its item before the model runs.
	subagents *subagentToolset
}

// prePromptTokens measures the projected complete request. Per message,
// mirror the wire's text forms exactly: user content alone; the
// assistant's whole wire text (text, reasoning text and signature, call
// names and arguments); each tool outcome's name and model-facing text.
// The tool-outcome sum doubles as toolMass — already-elided messages
// project as ~50-byte placeholders and weigh accordingly.
func prePromptTokens(instruction string, infos []*schema.ToolInfo,
	msgs []*schema.AgenticMessage, prompt string) (whole, toolMass int) {
	whole = utils.EstimateTokens(instruction)
	for _, info := range infos {
		raw, _ := json.Marshal(info)
		whole += utils.EstimateTokens(string(raw))
	}
	for _, m := range msgs {
		if m == nil {
			continue
		}
		text := wireText(m)
		if results := functionToolResults(m); len(results) > 0 {
			for _, r := range results {
				outcome := r.Name + toolResultText(r)
				toolMass += utils.EstimateTokens(outcome)
				whole += utils.EstimateTokens(outcome) + perMessageOverheadTokens
			}
			continue
		}
		whole += utils.EstimateTokens(text) + perMessageOverheadTokens
	}
	whole += utils.EstimateTokens(prompt)
	return whole, toolMass
}

// loadThread reads the agent's active thread once: the pointer, then
// the binding and the replay messages, in the order the run consumes
// them.
func (a *UserAgent) loadThread(ctx context.Context) (backend.AgentThread, error) {
	threadID, err := a.activeThreadID(ctx, a.state.agentID)
	if err != nil {
		return backend.AgentThread{}, err
	}
	return a.getAgentThread(ctx, a.state.agentID, threadID)
}

// preparePrompt runs the required pre-start work for one claimed prompt:
// resolve the model, load and check the active thread, fetch the
// persona fail-open, resolve tools, and run compaction or shake on the
// claim's context. A stop returns the context error; every other seam
// failure is returned for prepareFailure.
// incoming is what the run appends in place of a prompt — a host item's
// host-message rows; nil for an ordinary prompt.
func (a *UserAgent) preparePrompt(ctx context.Context, item *queuedItem, incoming []*schema.AgenticMessage) (*preparedPrompt, error) {
	if a.journal == nil {
		return nil, errors.New("no lifecycle journal configured")
	}
	if a.resolveModel == nil {
		return nil, errors.New("no model resolver configured")
	}
	if a.activeThreadID == nil || a.getAgentThread == nil {
		return nil, errors.New("no thread source configured")
	}

	model := item.model
	if item.kind == wstypes.QueueItemKindHost && model == nil {
		// A host run follows the active parent thread's latest started
		// prompt; resolve it when the host item is claimed, not when the
		// report was admitted, so prompt/thread changes before the run
		// are observed.
		entry, err := a.journal.LatestPromptModel(ctx, a.state.agentID)
		if err != nil {
			return nil, fmt.Errorf("resolve host item model: %w", err)
		}
		model = entry
	}
	cfg, err := a.resolveModel(ctx, model)
	if err != nil {
		return nil, err
	}
	thread, err := a.loadThread(ctx)
	if err != nil {
		return nil, err
	}
	// The provider credential is a known value for this run: observable
	// copies redact it exactly, whatever the pattern battery misses.
	a.setRunAPIKey(cfg.APIKey)
	// The one protocol check, before any history leaves or any row
	// changes: a bound thread accepts only its own protocol's models.
	if err := checkThreadProtocol(thread.ProviderProtocol, cfg); err != nil {
		return nil, err
	}

	// The persona is fetched per run: config edits apply to the next
	// prompt without lane churn. A missing config or a failed read
	// fails open — a persona-less answer beats none — and the rule-only
	// prompt is still measured and run.
	instruction := ""
	if a.getAgentConfig != nil {
		agentCfg, err := a.getAgentConfig(ctx, a.state.agentID)
		if err != nil {
			a.logger.Warn().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).
				Msg("fetch agent config; run proceeds without persona")
			instruction = BuildSystemPrompt(nil)
		} else {
			instruction = BuildSystemPrompt(agentCfg)
		}
	}
	// One assembly decision drives both memory surfaces: the recall
	// stage runs only while ready, and the memory tools are advertised
	// while enabled. The run consumes this decision for both, so a mode
	// change during a long pre-prompt compaction cannot split the two.
	// Host items deliver subagent reports internally, not user prompts:
	// they skip every memory surface, including the status read.
	memoryEnabled, memoryReady := false, false
	if item.kind != wstypes.QueueItemKindHost && a.memory != nil {
		memoryEnabled, memoryReady = a.memory.MemoryStatus(ctx)
	}

	// Tools arrive through their own seam — permissions and global
	// switches already applied, ready to wrap. The run's scrubber rides
	// the same resolution, empty toolset included.
	resolved, subagents, err := a.resolveRunToolset(ctx, a.state.agentID, triggerUser, memoryEnabled)
	if err != nil {
		return nil, err
	}
	a.setRunScrubber(resolved.Scrubber, cfg.APIKey)
	// The MCP section joins the instruction the pre-run measurement reads;
	// the run uses that instruction as its system prompt.
	instruction = appendMcpServers(instruction, resolved.Servers)

	window := cfg.ContextWindowTokens
	if window <= 0 {
		// Resolution answered zero — nothing declared, cataloged, or
		// stated: skip automation entirely; the prompt still runs.
		a.logger.Warn().Str("model", cfg.Model).Str("agent_id", a.state.agentID).
			Msg("pre-prompt automations: no known context window; skipped")
		return &preparedPrompt{
			thread: thread, cfg: cfg, instruction: instruction, tools: resolved,
			memoryEnabled: memoryEnabled, memoryReady: memoryReady, subagents: subagents,
		}, nil
	}

	replayed := replayView(thread.Messages)
	for {
		if runStopped(ctx) {
			return nil, ctx.Err()
		}
		prompt := item.content
		if item.kind == wstypes.QueueItemKindHost {
			// A host item's input is its host rows, not the queue label.
			prompt = ""
		}
		whole, toolMass := prePromptTokens(instruction, resolved.Infos, replayed, prompt)
		if len(incoming) > 0 {
			whole += estimateWireTokens("", nil, incoming)
		}
		if a.registry != nil {
			// The before-model inbox hook appends pending reports and
			// notices after prep, so the first-call budget must see them.
			whole += a.registry.PendingReportTokens(a.state.agentID)
		}
		if compactionEligible(replayed) && whole*100 >= prePromptCompactThreshold*window {
			// Compact decides first, unconditionally: no preceding
			// shake — the summary discards what a shake would reclaim.
			summary, err := func() (string, error) {
				a.setCompacting(true)
				defer a.setCompacting(false)
				return a.summarizeForCompaction(ctx, cfg, replayed, resolved.Scrubber)
			}()
			if err != nil {
				if runStopped(ctx) {
					return nil, ctx.Err()
				}
				// Degrade: an unrequested maintenance step must not
				// fail a submitted prompt.
				a.logger.Warn().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).
					Msg("pre-prompt automation: summarization failed; prompt proceeds uncompacted")
				break
			}
			if _, err := a.state.commitAndPublish(func() (*backend.JournalBatch, error) {
				_, batch, err := a.journal.RotateThreadCompacted(ctx, a.state.agentID, item.id, summary)
				return batch, err
			}); err != nil {
				if runStopped(ctx) {
					return nil, ctx.Err()
				}
				a.logger.Warn().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).
					Msg("pre-prompt automation: commit rotation; prompt proceeds uncompacted")
				break
			}
			// The successor projects a lone summary: eligibility skips
			// the compact branch, and the shake branch's near-zero
			// tool mass breaks the loop. The recall may legitimately
			// sit above the compact trigger — an oversized incoming
			// prompt — and the prompt then proceeds unchanged.
			reloaded, err := a.loadThread(ctx)
			if err != nil {
				return nil, err
			}
			thread = reloaded
			replayed = replayView(reloaded.Messages)
			continue
		}
		if toolMass*100 > prePromptShakeToolThreshold*window {
			// Direct call — zero events, nothing to publish.
			elided, err := a.journal.ShakeAgentContext(ctx, a.state.agentID)
			if err != nil {
				if runStopped(ctx) {
					return nil, ctx.Err()
				}
				a.logger.Warn().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).
					Msg("pre-prompt automation: shake failed; prompt proceeds")
				break
			}
			if elided == 0 {
				// Nothing elidable (protected newest-run rows): the
				// silent exit — proceed without a sound.
				break
			}
			reloaded, err := a.loadThread(ctx)
			if err != nil {
				return nil, err
			}
			thread = reloaded
			replayed = replayView(reloaded.Messages)
			continue
		}
		break
	}
	if runStopped(ctx) {
		return nil, ctx.Err()
	}
	return &preparedPrompt{
		thread: thread, cfg: cfg, instruction: instruction, tools: resolved,
		memoryEnabled: memoryEnabled, memoryReady: memoryReady, subagents: subagents,
	}, nil
}
