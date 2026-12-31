// Package tooladmission is the host's invocation boundary: every tool call
// — builtin or MCP — passes authorize → credential scan → capacity wait →
// re-authorize → audit → dispatch → scrub → bound → audit outcome here.
// A call denied cheaply never occupies a slot; a call that waited past a
// permission change is denied before dispatch.
//
// The gateway cannot own this: agent identity, the catalog, the vault and
// the audit store live in the backend, and the gateway may import only the
// backend's public surface. The run engine keeps its own defense-in-depth
// scrub.
package tooladmission

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"

	"time"
	"unicode/utf8"

	"golang.org/x/sync/semaphore"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/security"
)

// Policy codes carried in a denial notice. They are static: never
// interpolated with arguments, results or remote text.
const (
	CodePolicyDenied        = "policy_denied"
	CodeCredentialUseDenied = "credential_use_denied"
	CodeAuditUnavailable    = "audit_unavailable"
	CodeDeadlineExceeded    = "deadline_exceeded"
	CodeOutputLimitExceeded = "output_limit_exceeded"
)

// Delivered-output ceiling: the sanitized outcome, across all
// content blocks, with the truncation marker counted inside the budget.
const (
	MaxDeliveredBytes = 64 << 10
	truncationMarker  = "…[truncated by output limit]"
	// MaxCallTimeout is the administrator ceiling.
	MaxCallTimeout = 10 * time.Minute
)

// Limits is the admission capacity configuration. These are
// operator-set starting defaults, never model- or server-influenced.
type Limits struct {
	ConcurrencyPerServer int
	ConcurrencyGlobal    int
}

// DefaultLimits is the approved starting policy.
func DefaultLimits() Limits {
	return Limits{
		ConcurrencyPerServer: 4,
		ConcurrencyGlobal:    16,
	}
}

// DefaultCallTimeout bounds one invocation when the server sets none.
const DefaultCallTimeout = 30 * time.Second

// Options is what one wrapped invocation knows about its tool and its
// settings owner: exactly one of AgentID (an agent's run) and
// SubagentID (a subagent configuration's child run). The owner scopes
// authorization, audit, and revocation; a subagent never reads or
// writes an agent's rows, even one with the same textual id.
type Options struct {
	AgentID      string
	SubagentID   string
	ServerID     string // "" for built-ins
	CatalogID    string // "{id}:{remote}" or the built-in id
	KnownSecrets []string
	// SecretSets are live value sets (a rotating OAuth grant) the
	// scrubber follows for the whole life of the wrapped tool.
	SecretSets []*security.SecretSet
	Timeout    time.Duration
}

// ownerKey scopes this invocation's cancellation to its settings owner.
func (o Options) ownerKey() ownerKey {
	if o.SubagentID != "" {
		return subagentOwnerKey(o.SubagentID)
	}
	return agentOwnerKey(o.AgentID)
}

// Scrubber is the secret scrubber re-exported for backend's public
// surface: the gateway applies the same pattern battery at its fan-out.
type Scrubber = security.Scrubber

// NewPatternScrubber returns the pattern-only scrubber (no known values).
func NewPatternScrubber() *Scrubber { return security.NewPatternScrubber() }

// Admitter wraps invokables with the admission chain. One instance is
// shared by every run: the budgets are process-local by design.
type Admitter struct {
	limits   Limits
	queries  *db.Queries
	registry *CancelRegistry
	logger   zerolog.Logger

	mu      sync.Mutex
	pending map[int64]pendingOutcome
	// serverSlots is one weighted semaphore per server id; entries
	// persist for the process lifetime, bounded by distinct server
	// ids (same trade as mcpserver's pubLocks). globalSlot is the
	// process-wide budget every admitted call holds one unit of.
	serverSlots map[string]*semaphore.Weighted
	globalSlot  *semaphore.Weighted
}

// New builds the admitter over the query layer.
func New(queries *db.Queries, limits Limits, registry *CancelRegistry, logger zerolog.Logger) *Admitter {
	if registry == nil {
		registry = NewCancelRegistry()
	}
	admitter := &Admitter{
		limits:      limits,
		queries:     queries,
		registry:    registry,
		logger:      logger,
		pending:     make(map[int64]pendingOutcome),
		serverSlots: make(map[string]*semaphore.Weighted),
		globalSlot:  semaphore.NewWeighted(int64(limits.ConcurrencyGlobal)),
	}
	admitter.closeOrphans()
	return admitter
}

// closeOrphans reconciles the trail after a restart: an 'admitted'
// row has an unknown remote outcome, so it is closed as unknown rather
// than replayed.
func (a *Admitter) closeOrphans() {
	if a.queries == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	closed, err := a.queries.CloseOrphanAdmissions(ctx)
	if err != nil {
		a.logger.Error().Err(err).Msg("tool audit restart reconciliation failed")
		return
	}
	if closed > 0 {
		a.logger.Warn().Int64("rows", closed).Msg("tool audit closed orphaned admissions")
	}
}

// Registry exposes the cancellation registry (the API's revocation
// triggers call it).
func (a *Admitter) Registry() *CancelRegistry { return a.registry }

// Wrap rides one invokable on the admission chain.
func (a *Admitter) Wrap(inner tool.InvokableTool, info *schema.ToolInfo, opts Options) tool.InvokableTool {
	scrub := security.NewScrubber(opts.KnownSecrets)
	scrub.Watch(opts.SecretSets...)
	return &admittingTool{
		admitter: a, inner: inner, info: info, opts: opts,
		scrub: scrub,
	}
}

// admittingTool is one tool call under the admission chain.
type admittingTool struct {
	admitter *Admitter
	inner    tool.InvokableTool
	info     *schema.ToolInfo
	opts     Options
	// scrub is built once per wrapped tool — the exact values known at
	// build time, plus the watched grant sets, which rotate in place —
	// and reused by every invocation and every audit row through it.
	scrub *security.Scrubber
}

// Info passes the run's snapshot through unchanged.
func (t *admittingTool) Info(context.Context) (*schema.ToolInfo, error) { return t.info, nil }

// InvokableRun runs the ordered chain. Authorization, budget and audit
// failures become Ava's notice text — a normal tool result, so
// the run survives: a safe policy denial is an outcome, not an
// escalation prompt. A failed dispatch stays a Go error; the gateway
// hands its cause to the model as the call's result.
func (t *admittingTool) InvokableRun(ctx context.Context, argumentsInJSON string, opts ...tool.Option) (string, error) {
	a := t.admitter
	timeout := ResolveTimeout(t.opts.Timeout)
	// The budget starts before authorization and credential
	// lookup, and no stage may restart it.
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	callID := callIDFrom(ctx)

	// Registration is linearized with revocation. A withdrawal that
	// lands after authorization must still reach this call, so the call is
	// registered before the policy read and unregistered on every exit.
	unregister := a.registry.Register(t.opts.ownerKey(), t.opts.ServerID, t.opts.CatalogID, cancel)
	defer unregister()

	// A pre-dispatch stage that fails with the call budget already
	// stopped is a host decision, classified exactly as a lost capacity
	// wait: an expired deadline is the deadline denial, recorded detached
	// because the invocation context is done; a local cancel is an error,
	// never a policy decision. Called only when ctx.Err() != nil.
	stopped := func() (string, error) {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			a.recordDetached(t.opts, callID, "denial", CodeDeadlineExceeded, t.scrub)
			return CallFactNotRun.Notice(CodeDeadlineExceeded), nil
		}
		return "", errors.New("canceled locally before dispatch; remote never called")
	}

	// Authorization before capacity: a denied call never queues behind
	// admitted work, and denials stay fast even with a full budget.
	reason, err := a.authorize(ctx, t.opts)
	if err != nil {
		if ctx.Err() != nil {
			return stopped()
		}
		a.logger.Error().Err(err).Str("tool", t.opts.CatalogID).Msg("tool authorization unreadable")
		reason = CodePolicyDenied
	}
	if reason != "" {
		a.recordDenial(t.opts, callID, reason, t.scrub)
		return CallFactNotRun.Notice(reason), nil
	}

	// Caller-supplied data is checked before any authorized
	// credential injection. Arguments are never rewritten.
	if len(argumentFindings(argumentsInJSON, t.scrub)) > 0 {
		a.recordDenial(t.opts, callID, CodeCredentialUseDenied, t.scrub)
		return CallFactNotRun.Notice(CodeCredentialUseDenied), nil
	}

	// Capacity is awaited, not rejected: excess calls wait for a slot and
	// are admitted as one frees up, bounded by this call's own deadline.
	reason, err = a.acquire(ctx, t.opts.ServerID)
	if err != nil {
		// A local cancel is not a policy decision: nobody denied it.
		return "", errors.New("canceled locally while waiting for capacity; remote never called")
	}
	if reason != "" {
		a.recordDetached(t.opts, callID, "denial", reason, t.scrub)
		return CallFactNotRun.Notice(reason), nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		// The wait won its race with expiry: the slots are handed back
		// and the stop is classified exactly as a lost wait would be.
		a.release(t.opts.ServerID)
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			a.recordDetached(t.opts, callID, "denial", CodeDeadlineExceeded, t.scrub)
			return CallFactNotRun.Notice(CodeDeadlineExceeded), nil
		}
		return "", errors.New("canceled locally while waiting for capacity; remote never called")
	}
	defer a.release(t.opts.ServerID)

	// The wait may have straddled a permission change, so authority is
	// read again once capacity is held: the check that counts is the one
	// immediately before dispatch.
	reason, err = a.authorize(ctx, t.opts)
	if err != nil {
		if ctx.Err() != nil {
			return stopped()
		}
		a.logger.Error().Err(err).Str("tool", t.opts.CatalogID).Msg("tool authorization unreadable")
		reason = CodePolicyDenied
	}
	if reason != "" {
		a.recordDenial(t.opts, callID, reason, t.scrub)
		return CallFactNotRun.Notice(reason), nil
	}

	// While a previous outcome write is unrecorded, new
	// admissions stay blocked until the trail recovers.
	if err := a.recoverAudit(ctx); err != nil {
		if ctx.Err() != nil {
			return stopped()
		}
		a.logger.Error().Err(err).Str("tool", t.opts.CatalogID).Msg("tool audit still degraded")
		return CallFactNotRun.Notice(CodeAuditUnavailable), nil
	}

	// Durable admission before any external dispatch.
	auditID, err := a.insertAdmission(ctx, t.opts, callID, t.scrub)
	if err != nil {
		if ctx.Err() != nil {
			return stopped()
		}
		a.logger.Error().Err(err).Str("tool", t.opts.CatalogID).Msg("tool admission audit unavailable")
		return CallFactNotRun.Notice(CodeAuditUnavailable), nil
	}

	// A panic past this point leaves the remote outcome unknown: the
	// row is closed before the panic goes on, so the trail never shows
	// a call still admitted after it died.
	defer func() {
		if v := recover(); v != nil {
			a.closeAudit(auditID, "error", "panicked")
			panic(v)
		}
	}()

	result, dispatchErr := t.inner.InvokableRun(ctx, argumentsInJSON, opts...)
	if dispatchErr != nil {
		// Cancellation and expiry are host decisions with a known shape;
		// the remote outcome is unknown, and nothing is retried.
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			a.closeAudit(auditID, "error", CodeDeadlineExceeded)
			return CallFactUnknown.Notice(CodeDeadlineExceeded), nil
		case errors.Is(ctx.Err(), context.Canceled):
			a.closeAudit(auditID, "error", "canceled")
			return "", errors.New("canceled locally; remote outcome unknown")
		}
		// The error path is bounded too — a hostile remote cannot
		// push an unbounded body through the failure channel — and its
		// text is scrubbed structure-preservingly, like a result.
		scrubbed, errFindings := scrubResult(t.scrub, dispatchErr.Error())
		if len(errFindings) > 0 {
			a.recordDetached(t.opts, callID, "redaction", "redacted", t.scrub)
		}
		bounded, overflowed := boundOutcome(scrubbed)
		if overflowed {
			a.closeAudit(auditID, "error", CodeOutputLimitExceeded)
			return CallFactResultUnavailable.Notice(CodeOutputLimitExceeded), nil
		}
		if len(bounded) != len(scrubbed) {
			a.closeAudit(auditID, "error", CodeOutputLimitExceeded)
			return "", errors.New(bounded)
		}
		a.closeAudit(auditID, "error", "failed")
		return "", errors.New(scrubbed)
	}

	// Sanitize first, then bound, so clipping never splits a
	// value before whole-secret matching.
	sanitized, findings := scrubResult(t.scrub, result)
	bounded, overflowed := boundOutcome(sanitized)
	if overflowed {
		a.closeAudit(auditID, "error", CodeOutputLimitExceeded)
		if len(findings) > 0 {
			a.recordDetached(t.opts, callID, "redaction", "redacted", t.scrub)
		}
		return CallFactResultUnavailable.Notice(CodeOutputLimitExceeded), nil
	}
	if len(findings) > 0 {
		a.recordDetached(t.opts, callID, "redaction", "redacted", t.scrub)
	}
	a.closeAuditComplete(auditID, int64(len(bounded)))
	return bounded, nil
}

// argumentFindings reports the redactions found inside a tool-call
// argument payload. Escaped spellings are inspected in their
// decoded form — `"\u0063anary"` is the value it decodes to — and object
// keys are inspected too. The payload itself is never rewritten.
func argumentFindings(args string, s *security.Scrubber) []security.Finding {
	// One parse: a payload that is not exactly one decodable JSON value
	// takes the flat-text path. Decode alone is not enough — it stops
	// at the first value, so trailing data (`{"q":"x"} sk-…`) must fall
	// back to the whole-payload scan or a secret after the first value
	// escapes.
	dec := json.NewDecoder(strings.NewReader(args))
	dec.UseNumber()
	var tree any
	if err := dec.Decode(&tree); err != nil {
		_, findings := s.ScrubEscaped(args)
		return findings
	}
	var trailing any
	if dec.Decode(&trailing) != io.EOF {
		_, findings := s.ScrubEscaped(args)
		return findings
	}
	return s.ScrubFindingsIn(tree)
}

// scrubResult sanitizes one dispatch result: structured output is
// scrubbed per string, so numeric tokens survive and the envelope stays
// valid JSON; anything else takes the escape-aware flat path.
func scrubResult(s *security.Scrubber, in string) (string, []security.Finding) {
	if out, findings, ok := s.ScrubJSON(in); ok {
		return out, findings
	}
	return s.ScrubEscaped(in)
}

// callIDKey is the context key carrying the model's tool-call id.
type callIDKey struct{}

// WithCallID stamps the model's tool-call id onto an invocation context,
// so audit rows pair an admission with its outcome without storing any
// payload.
func WithCallID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, callIDKey{}, id)
}

// callIDFrom reads the stamped call id; an unknown id is recorded as
// "unknown", never minted.
func callIDFrom(ctx context.Context) string {
	if id, ok := ctx.Value(callIDKey{}).(string); ok && id != "" {
		return id
	}
	return "unknown"
}

// policyFold is the per-invocation authorization read: the current
// global switches, the owning server's switch and catalog state, the
// owner's parent gate, and its explicit opt-out. Both owner views
// answer the same shape.
type policyFold struct {
	serverID        sql.NullString
	toolEnabled     int64
	serverEnabled   int64
	catalogState    string
	gateOn          int64
	locallyDisabled bool
}

// authorize folds the per-invocation policy check for the invocation's
// settings owner: the current global switches, the owning server's
// switch and catalog state, the owner's parent gate and its explicit
// opt-out. A clean denial is a reason with no error; a read that
// failed returns the error for the caller to classify.
func (a *Admitter) authorize(ctx context.Context, opts Options) (string, error) {
	var fold policyFold
	var err error
	if opts.SubagentID != "" {
		var row db.AuthorizeSubagentToolCallRow
		row, err = a.queries.AuthorizeSubagentToolCall(ctx, db.AuthorizeSubagentToolCallParams{
			SubagentID: opts.SubagentID, ID: opts.CatalogID,
		})
		fold = policyFold{row.ServerID, row.ToolEnabled, row.ServerEnabled, row.CatalogState, row.GateOn, row.LocallyDisabled}
	} else {
		var row db.AuthorizeToolCallRow
		row, err = a.queries.AuthorizeToolCall(ctx, db.AuthorizeToolCallParams{
			AgentID: opts.AgentID, ID: opts.CatalogID,
		})
		fold = policyFold{row.ServerID, row.ToolEnabled, row.ServerEnabled, row.CatalogState, row.GateOn, row.LocallyDisabled}
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// The policy views join their owner: an unknown owner or
			// tool id resolves to no rows — a clean denial, not an
			// unreadable policy.
			return CodePolicyDenied, nil
		}
		return "", err
	}
	switch {
	case fold.toolEnabled != 1:
		return CodePolicyDenied, nil
	case fold.serverID.Valid && fold.serverEnabled != 1:
		return CodePolicyDenied, nil
	case fold.serverID.Valid && fold.catalogState != "active":
		return CodePolicyDenied, nil
	case fold.gateOn != 1:
		return CodePolicyDenied, nil
	case fold.locallyDisabled:
		return CodePolicyDenied, nil
	}
	return "", nil
}

// acquire waits for this call's capacity: a per-server slot first (MCP
// calls only — built-ins carry no server), then a global one. Waiting
// is bounded by the invocation context, so a full budget delays a call
// until its own deadline instead of failing it at once. On success both
// slots are held; release gives both back.
func (a *Admitter) acquire(ctx context.Context, serverID string) (string, error) {
	if serverID != "" {
		if err := a.serverSlot(serverID).Acquire(ctx, 1); err != nil {
			return a.waitStopped(ctx)
		}
	}
	if err := a.globalSlot.Acquire(ctx, 1); err != nil {
		if serverID != "" {
			a.serverSlot(serverID).Release(1)
		}
		return a.waitStopped(ctx)
	}
	return "", nil
}

// waitStopped classifies a stopped capacity wait: an expired deadline
// is the deadline denial; a local cancel is an error, not a policy
// decision. A server slot held when the global wait stopped is
// released by the caller.
func (a *Admitter) waitStopped(ctx context.Context) (string, error) {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return CodeDeadlineExceeded, nil
	}
	return "", ctx.Err()
}

// release frees the capacity a call holds — exactly the two units
// acquire took.
func (a *Admitter) release(serverID string) {
	a.globalSlot.Release(1)
	if serverID != "" {
		a.serverSlot(serverID).Release(1)
	}
}

// serverSlot returns (creating on first use) one server's semaphore.
// Entries persist for the process lifetime — bounded by distinct server
// ids, the same trade as mcpserver's pubLocks.
func (a *Admitter) serverSlot(serverID string) *semaphore.Weighted {
	a.mu.Lock()
	defer a.mu.Unlock()
	slot, ok := a.serverSlots[serverID]
	if !ok {
		slot = semaphore.NewWeighted(int64(a.limits.ConcurrencyPerServer))
		a.serverSlots[serverID] = slot
	}
	return slot
}

// boundOutcome enforces the delivered-output ceiling. Structured
// output is never byte-sliced into malformed JSON: it is reported as an
// overflow instead, and the caller returns a safe outcome.
func boundOutcome(s string) (bounded string, overflowed bool) {
	if len(s) <= MaxDeliveredBytes {
		return s, false
	}
	if json.Valid([]byte(s)) {
		return "", true
	}
	return BoundText(s), false
}

// BoundTextTo bounds free text to max bytes with a UTF-8-safe cut and
// the shared truncation marker. It never turns an answer into a
// structured denial: the caller already knows the value is text, not a
// protocol payload.
func BoundTextTo(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	if max <= len(truncationMarker) {
		return truncationMarker[:max]
	}
	keep := max - len(truncationMarker)
	for keep > 0 && !utf8.RuneStart(s[keep]) {
		keep--
	}
	return s[:keep] + truncationMarker
}

// BoundText bounds free text to the delivered-output ceiling.
func BoundText(s string) string {
	return BoundTextTo(s, MaxDeliveredBytes)
}

// DeliveredOutcome bounds one stored output for redelivery to the
// model: the same ceiling, marker, and structured-overflow answer the
// admission chain applies to a live tool's outcome.
func DeliveredOutcome(s string) string {
	bounded, overflowed := boundOutcome(s)
	if overflowed {
		return CallFactResultUnavailable.Notice(CodeOutputLimitExceeded)
	}
	return bounded
}

// ResolveTimeout maps a configured deadline to the effective one: the
// default when unset, clamped to the administrator ceiling.
func ResolveTimeout(d time.Duration) time.Duration {
	if d <= 0 {
		return DefaultCallTimeout
	}
	if d > MaxCallTimeout {
		return MaxCallTimeout
	}
	return d
}
