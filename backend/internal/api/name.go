package api

import (
	"fmt"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// MaxNameRunes caps a display name: it repeats in the sidebar, in error
// bodies and in every model-facing subagent list.
const MaxNameRunes = 100

// CheckName applies the display-name rule. It returns the name in NFC
// and a message when it breaks the rule — too long, or carrying a
// control, format or line-separator character; "" means the name is
// fine. Two names may differ only in a way a reader can see: a subagent
// name is listed to the model on one line and must be copied back
// exactly.
func CheckName(name string) (normalized, problem string) {
	normalized = norm.NFC.String(name)
	if utf8.RuneCountInString(normalized) > MaxNameRunes {
		return normalized, fmt.Sprintf("Name is limited to %d characters", MaxNameRunes)
	}
	for _, r := range normalized {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) ||
			unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return normalized, "Name cannot contain control or invisible characters"
		}
	}
	return normalized, ""
}
