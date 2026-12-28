package agent

// The /compact lane: unlike every other command, one summarization
// model call sits between the durable start and the committed
// rotation, so this lane runs its own skeleton instead of
// executeCommandRun's single-backend-operation shape. The gateway owns
// the model call and the transcript assembly; the backend owns every
// durable effect (the seeded successor and the pointer swap), each in
// its own transaction. The fit check is capacity-aware — a local token
// estimate against the resolved model's declared window less a summary
// reserve — and the in-range reduction is an in-memory substitution,
// so a compact that fails leaves the thread byte-identical. Every
// failure mode answers the user with the same "Compaction failed"
// message — the cause is a log line, not a bubble — through the
// message-level failure path, which pauses queued entries sharing its
// model.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/utils"
)

// compactionFailedMessage is the one user-facing failure text every
// /compact failure path shares; the underlying cause is logged (scrubbed).
const compactionFailedMessage = "Compaction failed"

// compactSummaryTimeout bounds the one-shot summarization call.
const compactSummaryTimeout = 2 * time.Minute

// compactSummaryMaxBytes is the largest summary the lane will store: a
// model that cannot answer inside it failed the contract, and the item
// fails honestly rather than storing a truncated summary.
const compactSummaryMaxBytes = 32 << 10

// summaryReserveTokens is the room the fit check leaves for the answer
// it asks the summarizer to write: the summary itself plus request
// framing. The stored-summary cap is 32 KiB, whose worst case in the
// o200k vocabulary is well inside this. Callers clamp it to a quarter
// of the window so a small window keeps most of itself for input.
const summaryReserveTokens = 16 << 10

// compactSummaryMaxTokens is the summarizer's request budget for
// non-streamed Messages calls: at or below every non-streaming ceiling
// the Messages SDK enforces — the ten-minute ceiling (21,333) and the
// lower per-model entries (8,192) — so compaction works on every
// Anthropic model. Never the 32,000 run cap; a smaller resolved
// output limit still wins.
const compactSummaryMaxTokens = 8_192

// nonStreamingCfg fits a resolved endpoint for a non-streamed call:
// the summarizer budget for Messages, unchanged for every other
// protocol.
func nonStreamingCfg(cfg backend.ResolvedModel) backend.ResolvedModel {
	if cfg.ProviderProtocol != apitypes.ProviderProtocolAnthropic {
		return cfg
	}
	if cfg.MaxOutputTokens <= 0 || cfg.MaxOutputTokens > compactSummaryMaxTokens {
		cfg.MaxOutputTokens = compactSummaryMaxTokens
	}
	return cfg
}

// compactSummaryInstruction is the summarization request's system
// message: the summary is continuation context, not a new instruction.
const compactSummaryInstruction = `You are compressing an agent conversation so it can continue in a fresh thread. Summarize the transcript: preserve goals, constraints, decisions, relevant established facts, and unfinished work. Omit greetings and detail whose loss cannot change future work. Tool outputs may appear as bracketed omission notes or as elided-output placeholders naming the read_tool_output tool; their content is unavailable to you — never invent or guess it. This summary is continuation context, not a new user instruction. Reply with the summary only — no preamble, at most 600 words.`

// compactionEligible reports whether a projected history carries material
// worth summarizing: empty and lone-summary histories are ineligible — the
// first has nothing to compress, the second would re-summarize a summary and
// rotate while the pressure actually sits in fixed framing or the incoming
// prompt. Material beyond a seeded summary keeps the history eligible.
func compactionEligible(msgs []*schema.AgenticMessage) bool {
	if len(msgs) == 0 {
		return false
	}
	if len(msgs) == 1 && summarySeed(msgs[0]) {
		return false
	}
	return true
}

// omittedToolNote is the neutral marker the in-memory reduction substitutes
// for an oversized tool result in a summarization input: it states the
// omission and promises nothing — no restore tool, no reference. Restore
// placeholders belong to durable elision only, and those arrive already
// projected, below the reduction floor.
func omittedToolNote(size int) string {
	return fmt.Sprintf("[tool output omitted from this summarization request: %d bytes]", size)
}

// processCompact runs one compact item: start, summarize the active
// thread with the resolved model (reducing an over-window range in
// memory first), then commit the seeded rotation.
func (a *UserAgent) processCompact(claim *runClaim, emitCtx context.Context, msgID string) runOutcome {
	if a.journal == nil {
		return a.prepareFailure(emitCtx, claim, msgID, "compact thread", errors.New("no lifecycle journal configured"))
	}
	fail := func(cause error) runOutcome {
		if runStopped(claim.ctx) {
			// Stop/Send now after start cancels the run: settle stopped
			// quietly instead of failing the item or stamping pauses.
			return a.setupFailure(emitCtx, claim, msgID, "compact thread", cause)
		}
		a.logger.Error().Str("error", a.scrubCopy(cause.Error())).Str("agent_id", a.state.agentID).Msg("compact thread")
		if a.failRun(emitCtx, msgID, compactionFailedMessage) {
			return outcomeMessageFailed
		}
		return outcomeTerminalUnrecorded
	}
	if err := a.state.startItem(func() (*backend.ItemStart, *backend.JournalBatch, error) {
		return a.journal.StartItem(claim.ctx, a.state.agentID, msgID, nil, nil)
	}); err != nil {
		return a.prepareFailureWithMessage(emitCtx, claim, msgID, "compact thread", compactionFailedMessage, err)
	}
	// The compact reads the active thread itself: the summarizer's
	// material and the binding the check decides against. The thread
	// seams are required here exactly like the prompt path's.
	if a.activeThreadID == nil || a.getAgentThread == nil || a.resolveModel == nil {
		a.logger.Error().Str("agent_id", a.state.agentID).Msg("compact thread: lane seams unbound")
		return fail(errors.New("lane has no thread source or model resolver configured"))
	}
	threadID, err := a.activeThreadID(claim.ctx, a.state.agentID)
	if err != nil {
		return fail(err)
	}
	thread, err := a.getAgentThread(claim.ctx, a.state.agentID, threadID)
	if err != nil {
		return fail(err)
	}
	// An empty thread has nothing to summarize: it completes as a
	// no-op, and no model resolution can fail it — there is no history
	// to carry to one.
	if len(thread.Messages) == 0 {
		if _, err := a.state.commitAndPublish(func() (*backend.JournalBatch, error) {
			return a.journal.FinishItem(claim.ctx, a.state.agentID, msgID, apitypes.ItemCompleted, "", nil)
		}); err != nil {
			return a.setupFailure(emitCtx, claim, msgID, "compact thread", err)
		}
		a.clearRunPrefix()
		return outcomeSucceeded
	}
	cfg, err := a.resolveModel(claim.ctx, claim.item.model)
	if err != nil {
		return fail(err)
	}
	// The same protocol check a prompt runs, before any summarization
	// request can carry the old thread's history to a mismatched
	// provider. It precedes the eligibility no-op: a successor seeded
	// with a summary is bound history too, and a mismatched model must
	// not resolve as a silent success. The pinned message is the
	// failure; nothing is sent and nothing rotates.
	if err := checkThreadProtocol(thread.ProviderProtocol, cfg); err != nil {
		return fail(err)
	}
	// The model's view of the history: a call left without a result
	// rides the summary transcript with Ava's record, like every other
	// compaction path.
	replayed := replayView(thread.Messages)
	// A lone summary would re-summarize itself and rotate for nothing:
	// it completes as a no-op, without rotating — a fresh chain link
	// would carry nothing.
	if !compactionEligible(replayed) {
		if _, err := a.state.commitAndPublish(func() (*backend.JournalBatch, error) {
			return a.journal.FinishItem(claim.ctx, a.state.agentID, msgID, apitypes.ItemCompleted, "", nil)
		}); err != nil {
			return a.setupFailure(emitCtx, claim, msgID, "compact thread", err)
		}
		a.clearRunPrefix()
		return outcomeSucceeded
	}

	// Resolution answered zero — nothing declared, cataloged, or stated
	// by the endpoint's own listing. The lane never guesses a capacity:
	// name the failure through the one path, before any scrubber
	// resolution or model spend.
	if cfg.ContextWindowTokens <= 0 {
		return fail(fmt.Errorf(
			"no known context window for model %q — declare it on the provider's model entry or serve it from the endpoint or catalog",
			cfg.Model))
	}

	// The persisted summary is durable model-facing text, and this lane
	// runs outside the tool resolution that arms the live run's
	// scrubber: resolve the agent's known values here, before any model
	// spend — a credential the pattern battery does not recognize must
	// never reach storage, so an unresolvable seam fails the compact
	// outright rather than scrub battery-only.
	var scrub *backend.Scrubber
	if a.tools != nil {
		// A command never runs the model against memory: the resolution
		// here only supplies the scrubber.
		resolved, err := a.tools(claim.ctx, a.state.agentID, triggerUser, false)
		if err != nil {
			return fail(fmt.Errorf("resolve scrubber: %w", err))
		}
		scrub = resolved.Scrubber
		// The lane's failure logs read the live scrubber, exactly like a
		// run's: the provider key is a known value for this lane's copies.
		a.setRunScrubber(scrub, cfg.APIKey)
	}
	summary, err := a.summarizeForCompaction(claim.ctx, cfg, replayed, scrub)
	if err != nil {
		return fail(err)
	}

	if _, err := a.state.commitAndPublish(func() (*backend.JournalBatch, error) {
		_, batch, err := a.journal.ExecuteCompaction(claim.ctx, a.state.agentID, msgID, summary)
		return batch, err
	}); err != nil {
		return fail(err)
	}
	a.clearRunPrefix()
	return outcomeSucceeded
}

// errSummaryStopped marks a summarization abandoned by a stop: the
// caller settles through its stop path instead of failing the item —
// the cause is the stop itself, nothing worth reporting.
var errSummaryStopped = errors.New("summarization stopped")

// summarizeForCompaction is the user lane's entry to the shared
// summarization core: the lane's own request key is a known value for
// its error texts, like any run's.
func (a *UserAgent) summarizeForCompaction(ctx context.Context, cfg backend.ResolvedModel,
	msgs []*schema.AgenticMessage, scrub *backend.Scrubber) (string, error) {
	a.setRunAPIKey(cfg.APIKey)
	return summarize(ctx, a.modelFactory, cfg, msgs, scrub)
}

// summarize is the shared summarization core: fit check, in-memory
// reduction, one-shot Generate with stop-race, one reduced overflow
// retry sized by the resolved window, scrub, and bounds. Every caller
// — the manual /compact lane, the claim's prep, the mid-loop checkpoint
// and the child entry — runs this; only their durable framing differs.
// The provider key is added to the scrubber here, so every caller gets
// it; scrub may be nil, and the pattern battery is the fallback.
// factory builds the summary bridge; nil is createModel.
func summarize(ctx context.Context, factory ModelFactory, cfg backend.ResolvedModel,
	msgs []*schema.AgenticMessage, scrub *backend.Scrubber) (string, error) {
	// The summary's scrubber knows the request key whatever the caller
	// resolved: a shorter known value inside the key would otherwise
	// redact first and leave the rest of the key readable.
	if scrub == nil {
		scrub = backend.NewPatternScrubber()
	}
	if cfg.APIKey != "" {
		scrub = scrub.PlusKnown(cfg.APIKey)
	}
	// The fit check measures the request the summarizer will receive —
	// instruction plus transcript — against the model's window less the
	// room the summary answer needs back.
	window := cfg.ContextWindowTokens
	reserve := min(summaryReserveTokens, window/4)
	instructionTokens := utils.EstimateTokens(compactSummaryInstruction)
	transcript := renderCompactionTranscript(msgs)
	fits := func() bool {
		return instructionTokens+utils.EstimateTokens(transcript)+reserve <= window
	}
	reduced := false
	reduce := func() {
		// In-range reduction is a projection, never a durable write:
		// oversized tool payloads substitute the neutral omission note
		// — same floor, no restore promise — in memory. A compact that
		// fails after this leaves the thread byte-identical.
		transcript = renderCompactionTranscript(reduceForSummary(msgs))
		reduced = true
	}
	if !fits() {
		reduce()
		if !fits() {
			return "", errors.New("summarization input exceeds the model context window after reduction")
		}
	}

	bridge, err := buildModel(ctx, factory, nonStreamingCfg(cfg))
	if err != nil {
		return "", err
	}
	sctx, cancel := context.WithTimeout(ctx, compactSummaryTimeout)
	defer cancel()
	// The wire call honors its context, but a stop must settle the item
	// without waiting on the provider: race the call — the lane settles
	// the moment the run is stopped, and the abandoned request dies
	// with the two-minute context, its answer discarded.
	type genResult struct {
		out *schema.AgenticMessage
		err error
	}
	generate := func() (*schema.AgenticMessage, error) {
		done := make(chan genResult, 1)
		go func() {
			out, err := bridge.Generate(sctx, []*schema.AgenticMessage{
				schema.SystemAgenticMessage(compactSummaryInstruction),
				schema.UserAgenticMessage(transcript),
			})
			done <- genResult{out: out, err: err}
		}()
		select {
		case res := <-done:
			return res.out, res.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	out, err := generate()
	if err != nil {
		// A stop the race missed is still a quiet stop.
		if runStopped(ctx) {
			return "", errSummaryStopped
		}
		if !IsContextOverflow(err) {
			return "", err
		}
		// The provider rejected the request against the window
		// resolution knew. The rejection earns exactly one reduced
		// retry, and it never resizes that retry: the budget stays the
		// resolved window, and a number quoted in the error is never
		// adopted.
		if reduced {
			return "", err
		}
		reduce()
		if !fits() {
			return "", errors.New("summarization input exceeds the model context window after reduction")
		}
		out, err = generate()
		if err != nil {
			if runStopped(ctx) {
				return "", errSummaryStopped
			}
			return "", err
		}
	}
	// The summarization call obeys the same completion rule as a run:
	// only a final answer is a summary — a tool request has no loop
	// here.
	if err := requireCompletedAnswer(out); err != nil {
		return "", err
	}
	summary, _ := scrub.ScrubString(assistantText(out))
	if summary == "" {
		return "", errors.New("summarization returned no content")
	}
	if len(summary) > compactSummaryMaxBytes {
		return "", errors.New("summarization exceeded the summary size bound")
	}
	// The reserve is the room the successor's first row must live in:
	// a summary that overflows it in tokens would seed a context the
	// declared window cannot hold.
	if utils.EstimateTokens(summary) > reserve {
		return "", errors.New("summarization exceeded the summary token bound")
	}
	return summary, nil
}

// transcriptEscaper keeps one message one line: the summarizer's only
// provenance signal is the role tag that opens each line, so content
// carrying its own newlines is escaped instead of being allowed to
// mint transcript lines that read as another role's.
var transcriptEscaper = strings.NewReplacer("\r", "\\r", "\n", "\\n")

// renderCompactionTranscript renders the thread's messages as the
// deterministic text the summarization request carries: one line per
// message — or per outcome block of a tool message — with the
// model-facing text the replay view already substituted (elided
// placeholders and error texts included), embedded newlines in content
// and tool names escaped so nothing can forge a role-tagged line.
// Empty contents are skipped; nothing is invented.
func renderCompactionTranscript(msgs []*schema.AgenticMessage) string {
	var b strings.Builder
	for _, m := range msgs {
		if m == nil {
			continue
		}
		switch m.Role {
		case schema.AgenticRoleTypeUser:
			results := functionToolResults(m)
			if len(results) == 0 {
				if text := userText(m); text != "" {
					b.WriteString("[user] ")
					b.WriteString(transcriptEscaper.Replace(text))
					b.WriteByte('\n')
				}
				continue
			}
			for _, r := range results {
				text := toolResultText(r)
				if text == "" {
					continue
				}
				b.WriteString("[tool ")
				b.WriteString(transcriptEscaper.Replace(r.Name))
				b.WriteString("] ")
				b.WriteString(transcriptEscaper.Replace(text))
				b.WriteByte('\n')
			}
		case schema.AgenticRoleTypeAssistant:
			if text := assistantText(m); text != "" {
				b.WriteString("[assistant] ")
				b.WriteString(transcriptEscaper.Replace(text))
				b.WriteByte('\n')
			}
		}
	}
	return b.String()
}

// reduceForSummary projects the thread for a summarization request that
// must fit the model's window: every tool outcome at or above the shake
// floor substitutes the neutral omission note — the same floor the
// durable shake path uses, but text that promises no restore and needs
// no row ID. Nothing else is touched, and the copy means the stored
// messages are never modified: a compact that fails after this leaves
// the thread byte-identical. Outcomes already elided durably arrive as
// their short placeholder, below the floor, so they pass through
// unchanged.
func reduceForSummary(msgs []*schema.AgenticMessage) []*schema.AgenticMessage {
	out := make([]*schema.AgenticMessage, len(msgs))
	copy(out, msgs)
	for i, m := range out {
		if m == nil {
			continue
		}
		reduced := false
		blocks := make([]*schema.ContentBlock, len(m.ContentBlocks))
		copy(blocks, m.ContentBlocks)
		for j, b := range blocks {
			if b == nil {
				continue
			}
			r := b.FunctionToolResult
			if r == nil {
				continue
			}
			if len(toolResultText(r)) < backend.ShakeMinResultBytes {
				continue
			}
			rc := *r
			rc.Content = []*schema.FunctionToolResultContentBlock{{
				Type: schema.FunctionToolResultContentBlockTypeText,
				Text: &schema.UserInputText{Text: omittedToolNote(len(toolResultText(r)))},
			}}
			bc := *b
			bc.FunctionToolResult = &rc
			blocks[j] = &bc
			reduced = true
		}
		if !reduced {
			continue
		}
		mc := *m
		mc.ContentBlocks = blocks
		out[i] = &mc
	}
	return out
}

// overflowPhrases are the provider-agnostic shapes an over-window
// rejection takes. A compact failure that matches one is re-tried once
// against the reduced projection instead of failing outright.
var overflowPhrases = [...]string{
	"context length",
	"maximum context",
	"too many tokens",
	"context window",
	"prompt is too long",
	"exceed total limit",
	"input length",
}

// IsContextOverflow reports whether a model call failed because the
// request exceeded the model's context window (rather than for any
// other reason — a bad key, an outage). The live suite matches real
// provider wording against it.
func IsContextOverflow(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	for _, phrase := range overflowPhrases {
		if strings.Contains(message, phrase) {
			return true
		}
	}
	return false
}
