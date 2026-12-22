package backend

// Identities the gateway stamps onto a child tool invocation's context.
// They are host bookkeeping, not agent state: a nested execution links
// to the parent invocation that started it.

import "context"

type invocationIDKey struct{}

// WithToolInvocationID stamps the server-minted invocation id — the key
// the parent's tool-call rows are recorded under — onto an invocation
// context, so work started inside the invocation can name it.
func WithToolInvocationID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, invocationIDKey{}, id)
}

// ToolInvocationID reads the stamped invocation id; "" when none is.
func ToolInvocationID(ctx context.Context) string {
	id, _ := ctx.Value(invocationIDKey{}).(string)
	return id
}
