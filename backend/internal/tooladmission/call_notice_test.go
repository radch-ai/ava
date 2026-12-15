package tooladmission_test

import (
	"testing"

	"github.com/radch-ai/ava/backend/internal/tooladmission"
)

func TestCallFactNotice(t *testing.T) {
	tail := "\nThis is Ava's record of the call, not the tool's answer."
	cases := []struct {
		name   string
		fact   tooladmission.CallFact
		reason string
		want   string
	}{
		{"not run keeps policy_denied", tooladmission.CallFactNotRun, "policy_denied",
			"[tool call: not run]\nReason: policy_denied. Ava stopped this call before the tool ran." + tail},
		{"not run keeps credential_use_denied", tooladmission.CallFactNotRun, "credential_use_denied",
			"[tool call: not run]\nReason: credential_use_denied. Ava stopped this call before the tool ran." + tail},
		{"not run keeps audit_unavailable", tooladmission.CallFactNotRun, "audit_unavailable",
			"[tool call: not run]\nReason: audit_unavailable. Ava stopped this call before the tool ran." + tail},
		{"unknown names its reason", tooladmission.CallFactUnknown, "deadline_exceeded",
			"[tool call: outcome unknown]\nReason: deadline_exceeded. The tool may or may not have run." + tail},
		{"unknown with no record", tooladmission.CallFactUnknown, "",
			"[tool call: outcome unknown]\nAva has no recorded result for this call. It may or may not have run." + tail},
		{"result unavailable", tooladmission.CallFactResultUnavailable, "output_limit_exceeded",
			"[tool call: result unavailable]\nReason: output_limit_exceeded. Ava could not deliver the tool's result. This says nothing about whether the action succeeded." + tail},
		{"not run with no reason keeps its own fact", tooladmission.CallFactNotRun, "",
			"[tool call: not run]\nAva stopped this call before the tool ran." + tail},
		{"result unavailable with no reason keeps its own fact", tooladmission.CallFactResultUnavailable, "",
			"[tool call: result unavailable]\nAva could not deliver the tool's result. This says nothing about whether the action succeeded." + tail},
	}
	for _, tc := range cases {
		if got := tc.fact.Notice(tc.reason); got != tc.want {
			t.Errorf("%s: Notice(%q) = %q, want %q", tc.name, tc.reason, got, tc.want)
		}
	}
}

func TestCallFactZeroValueIsUnknown(t *testing.T) {
	var fact tooladmission.CallFact
	if fact != tooladmission.CallFactUnknown {
		t.Fatalf("zero CallFact = %v, want CallFactUnknown: a missing fact must never claim the tool did not run", fact)
	}
}
