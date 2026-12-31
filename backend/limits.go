package backend

// Admission policy types re-exported through backend's public surface: the
// binary binds them from the environment, and the gateway needs no access
// to backend/internal/*.

import (
	"context"

	"github.com/radch-ai/ava/backend/internal/security"
	"github.com/radch-ai/ava/backend/internal/tooladmission"
)

// ToolLimits is the invocation capacity budget: per MCP server and across
// the whole process, builtins included.
type ToolLimits = tooladmission.Limits

// DefaultToolLimits returns the approved starting policy.
func DefaultToolLimits() ToolLimits { return tooladmission.DefaultLimits() }

// WithToolCallID stamps the model's tool-call id onto an invocation
// context, so audit admission and outcome rows pair without either
// storing a payload.
func WithToolCallID(ctx context.Context, id string) context.Context {
	return tooladmission.WithCallID(ctx, id)
}

// NewPatternScrubber returns the pattern-only scrubber: the gateway's
// defense-in-depth fan-out boundary.
func NewPatternScrubber() *tooladmission.Scrubber {
	return tooladmission.NewPatternScrubber()
}

// NewScrubber returns a scrubber over the given known values plus the
// pattern battery — the same constructor the MCP toolset uses.
func NewScrubber(known []string) *tooladmission.Scrubber {
	return security.NewScrubber(known)
}

// CallFact is what Ava knows about a tool call when the result is its
// own record rather than the tool's output; the gateway renders it
// through Notice.
type CallFact = tooladmission.CallFact

// The facts a notice may state, beside the type for the gateway.
const (
	CallFactUnknown           = tooladmission.CallFactUnknown
	CallFactNotRun            = tooladmission.CallFactNotRun
	CallFactResultUnavailable = tooladmission.CallFactResultUnavailable
)

// MaxDeliveredBytes is the delivered-output ceiling every tool outcome
// respects — a result or a failed call's cause alike.
const MaxDeliveredBytes = tooladmission.MaxDeliveredBytes

// DeliveredOutcome bounds one stored output for redelivery to the
// model: the same ceiling, marker, and structured-overflow answer the
// admission chain applies to a live tool's outcome.
func DeliveredOutcome(s string) string { return tooladmission.DeliveredOutcome(s) }

// BoundHandoffText bounds one child report for delivery to the model:
// the delivered-output ceiling, a UTF-8-safe cut, and the shared
// truncation marker. Free text is cut, never replaced by a structured
// denial — a child's report is an answer, not a protocol payload.
func BoundHandoffText(content string) string {
	return BoundHandoffTextTo(content, MaxDeliveredBytes)
}

// BoundHandoffTextTo bounds free text to an explicit byte budget with
// the same UTF-8-safe cut and truncation marker.
func BoundHandoffTextTo(content string, maxBytes int) string {
	return tooladmission.BoundTextTo(content, maxBytes)
}
