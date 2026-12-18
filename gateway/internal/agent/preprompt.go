package agent

// The lane-level pre-prompt automation: before a prompt-kind item is
// claimed, one checker measures the projected complete request against
// the resolved model's window and — compact threshold first, then the
// tool-mass shake threshold below it — runs the existing engines in
// their itemless forms. The prompt stays queued while any action runs;
// it claims only after the checker settles, so its user row commits
// once, directly into the resulting thread. The checker also runs the
// one thread-protocol check before any automation can spend the
// thread's history; a mismatch degrades to a nil handoff, and the
// run's own check then fails the prompt with the pinned message.
// Every other seam failure of the checker's own degrades to a nil
// handoff: the ordinary run path then behaves exactly as before.

import (
	"context"
	"encoding/json"

	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend"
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

// prePromptHandoff carries the checker's single read and resolutions
// to the run: the loaded thread (binding plus the pre-prompt messages,
// post-rotation or post-shake when either ran — the incoming prompt is
// NOT among them), the resolved model, persona instruction, and tool
// set. The no-action path performs no second thread read and no second
// resolution; the run appends the incoming prompt message and proceeds.
type prePromptHandoff struct {
	item        *queuedItem
	thread      backend.AgentThread
	cfg         backend.ResolvedModel
	instruction string
	tools       backend.RunTools
	// memoryEnabled and memoryReady are the checker's one memory
	// decision; the run uses both for recall and tool registration.
	memoryEnabled bool
	memoryReady   bool
}

// matches reports whether the checker measured the item the claim
// took, on the selection the run will actually resolve. A send-now
// rebind makes the selection differ, and the stale handoff is dropped.
func (h *prePromptHandoff) matches(claim *runClaim) bool {
	if h == nil || h.item == nil || claim == nil || claim.item == nil {
		return false
	}
	return h.item.id == claim.item.id && sameModelEntry(h.item.model, claim.item.model)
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

// prePromptCheck runs the lane-level automation for one queued prompt
// item before it is claimed. Every seam failure of its own degrades to
// a nil handoff — the ordinary run path then behaves exactly as
// before; the checker never introduces a new failure mode.
func (a *UserAgent) prePromptCheck(ctx context.Context, item *queuedItem) *prePromptHandoff {
	// Unbound seams — unit-test constructions and half-wired lanes —
	// skip the checker; the run's own guards own their failures.
	if a.resolveModel == nil || a.activeThreadID == nil || a.getAgentThread == nil || a.journal == nil {
		return nil
	}
	cfg, err := a.resolveModel(ctx, item.model)
	if err != nil {
		a.logger.Warn().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).
			Msg("pre-prompt check: resolve model; prompt runs unchecked")
		return nil
	}
	thread, err := a.loadThread(ctx)
	if err != nil {
		a.logger.Warn().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).
			Msg("pre-prompt check: load thread; prompt runs unchecked")
		return nil
	}
	// The model's view of the history: a call left without a result
	// stays with Ava's record after it, so the measurement and the
	// summary range read the same view the request will carry.
	replayed := replayView(thread.Messages)
	// The protocol check owns the thread before any automation may
	// spend its history: a mismatched model gets no compaction, no
	// shake, and no handoff — the run's own check fails the prompt
	// with the pinned message, exactly like a failed start.
	if err := checkThreadProtocol(thread.ProviderProtocol, cfg); err != nil {
		a.logger.Warn().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).
			Msg("pre-prompt check: thread protocol mismatch; prompt fails at its own check")
		return nil
	}
	// The persona mirrors the run's block: a missing config or a
	// failed read fails open — a persona-less projection beats none —
	// and the rule-only prompt is still measured, like the run's own.
	instruction := ""
	if a.getAgentConfig != nil {
		cfg2, err := a.getAgentConfig(ctx, a.state.agentID)
		if err != nil {
			a.logger.Warn().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).
				Msg("pre-prompt check: fetch agent config; measuring without persona")
			instruction = BuildSystemPrompt(nil)
		} else {
			instruction = BuildSystemPrompt(cfg2)
		}
	}
	// The checker's one memory decision rides the handoff: the run
	// uses it for both recall and tool registration, so a mode change
	// during a long pre-prompt compaction cannot split the two.
	memoryEnabled, memoryReady := false, false
	if a.memory != nil {
		memoryEnabled, memoryReady = a.memory.MemoryStatus(ctx)
	}
	var tools backend.RunTools
	if a.tools != nil {
		resolved, err := a.tools(ctx, a.state.agentID, triggerUser, memoryEnabled)
		if err != nil {
			a.logger.Warn().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).
				Msg("pre-prompt check: resolve tools; prompt runs unchecked")
			return nil
		}
		tools = resolved
	}
	handoff := &prePromptHandoff{
		item:          item,
		thread:        thread,
		cfg:           cfg,
		instruction:   instruction,
		tools:         tools,
		memoryEnabled: memoryEnabled,
		memoryReady:   memoryReady,
	}
	window := cfg.ContextWindowTokens
	if window <= 0 {
		// Resolution answered zero — nothing declared, cataloged, or
		// stated: skip automation entirely; the prompt still runs.
		a.logger.Warn().Str("model", cfg.Model).Str("agent_id", a.state.agentID).
			Msg("pre-prompt check: no known context window; automation skipped")
		return handoff
	}
	for {
		if runStopped(ctx) {
			// Stop semantics: the claim that follows runs the prompt
			// with no automation.
			return nil
		}
		whole, toolMass := prePromptTokens(instruction, tools.Infos, replayed, item.content)
		if compactionEligible(replayed) && whole*100 >= prePromptCompactThreshold*window {
			// Compact decides first, unconditionally: no preceding
			// shake — the summary discards what a shake would reclaim.
			a.setCompacting(true)
			summary, err := a.summarizeForCompaction(ctx, cfg, replayed, tools.Scrubber)
			a.setCompacting(false)
			if err != nil {
				// Degrade: an unrequested maintenance step must not
				// kill a submitted prompt.
				a.logger.Warn().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).
					Msg("pre-prompt check: summarization failed; prompt proceeds uncompacted")
				break
			}
			if _, err := a.state.commitAndPublish(func() (*backend.JournalBatch, error) {
				_, batch, err := a.journal.RotateThreadCompacted(ctx, a.state.agentID, item.id, summary)
				return batch, err
			}); err != nil {
				a.logger.Warn().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).
					Msg("pre-prompt check: commit rotation; prompt proceeds uncompacted")
				break
			}
			// The successor projects a lone summary: eligibility skips
			// the compact branch, and the shake branch's near-zero
			// tool mass breaks the loop. The recall may legitimately
			// sit above the compact trigger — an oversized incoming
			// prompt — and the prompt then proceeds unchanged; an
			// unfit request fails at the provider through the existing
			// error path.
			reloaded, err := a.loadThread(ctx)
			if err != nil {
				a.logger.Warn().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).
					Msg("pre-prompt check: reload thread; prompt proceeds")
				break
			}
			thread = reloaded
			replayed = replayView(reloaded.Messages)
			handoff.thread = reloaded
			continue
		}
		if toolMass*100 > prePromptShakeToolThreshold*window {
			// Direct call — zero events, nothing to publish.
			elided, err := a.journal.ShakeAgentContext(ctx, a.state.agentID)
			if err != nil {
				a.logger.Warn().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).
					Msg("pre-prompt check: shake failed; prompt proceeds")
				break
			}
			if elided == 0 {
				// Nothing elidable (protected newest-run rows): the
				// silent exit — proceed without a sound.
				break
			}
			reloaded, err := a.loadThread(ctx)
			if err != nil {
				a.logger.Warn().Str("error", a.scrubCopy(err.Error())).Str("agent_id", a.state.agentID).
					Msg("pre-prompt check: reload thread; prompt proceeds")
				break
			}
			thread = reloaded
			replayed = replayView(reloaded.Messages)
			handoff.thread = reloaded
			continue
		}
		break
	}
	if runStopped(ctx) {
		return nil
	}
	return handoff
}

// runPrePromptCheck brackets one checker run: its context is minted
// from the lane's root and registered for interruption, and the
// compacting flag is unconditionally retired on exit so a degrade can
// never leave it stuck.
func (a *UserAgent) runPrePromptCheck(item *queuedItem) *prePromptHandoff {
	ctx, cancel := context.WithCancel(a.state.rootCtx)
	a.state.setChecking(item, cancel)
	defer func() {
		cancel()
		a.state.clearChecking()
		a.setCompacting(false)
	}()
	return a.prePromptCheck(ctx, item)
}
