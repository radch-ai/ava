package agent

// The one thread-protocol check, shared by every path that is about to
// send a thread's history to a model: the plain prompt (handoff or not)
// and the manual /compact. An unbound thread permits either protocol;
// a bound thread permits different providers or models of the same
// protocol, and nothing else — no silent model switch, no rebind.

import (
	"fmt"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
)

// checkThreadProtocol compares a thread's stored binding with the
// model a request resolved to. A nil binding passes — the thread is
// unbound and either protocol may start it — and an equal pair passes.
// A mismatch fails with the one pinned message, before any history
// leaves or any row changes.
func checkThreadProtocol(binding *apitypes.ProviderProtocol, cfg backend.ResolvedModel) error {
	if binding == nil || *binding == cfg.ProviderProtocol {
		return nil
	}
	return fmt.Errorf("this thread's history is bound to %s; model %q uses %s — use /new or /compact to switch providers",
		*binding, cfg.Model, cfg.ProviderProtocol)
}
