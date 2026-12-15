package tooladmission

// CallFact is what Ava knows about a tool call when it supplies the
// result itself. The zero value is the unknown fact: a missing fact
// never claims the tool did not run.
type CallFact int

const (
	// CallFactUnknown: the call ended before any result existed. The
	// tool may or may not have run.
	CallFactUnknown CallFact = iota
	// CallFactNotRun: Ava stopped the call before the tool ran.
	CallFactNotRun
	// CallFactResultUnavailable: the tool was called, and Ava could not
	// deliver its result.
	CallFactResultUnavailable
)

// Notice renders the record Ava writes into a tool result when it
// blocks a call, cannot deliver a result, or finds a call without one:
// the fact, the reason code verbatim, and the line that separates a
// record from an answer. reason is empty only for the record replay
// gives a call that has no result; another fact with an empty reason
// still states its own sentence, never the unknown one.
func (f CallFact) Notice(reason string) string {
	var head, said string
	switch f {
	case CallFactNotRun:
		head, said = "not run", "Ava stopped this call before the tool ran."
	case CallFactResultUnavailable:
		head, said = "result unavailable",
			"Ava could not deliver the tool's result. This says nothing about whether the action succeeded."
	default:
		head, said = "outcome unknown", "The tool may or may not have run."
	}
	middle := "Ava has no recorded result for this call. It may or may not have run."
	switch {
	case reason != "":
		middle = "Reason: " + reason + ". " + said
	case f != CallFactUnknown:
		middle = said
	}
	return "[tool call: " + head + "]\n" + middle +
		"\nThis is Ava's record of the call, not the tool's answer."
}
