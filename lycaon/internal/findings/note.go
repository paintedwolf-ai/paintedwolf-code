package findings

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/policycode"
)

// RefMaxBytes bounds a finding's evidence reference.
const RefMaxBytes = 512

// Note is a finding as its author writes it.
type Note struct{ Summary, Body, Ref string }

// InvalidError refuses a note that cannot be stored.
type InvalidError struct {
	Code policycode.Code
	Data map[string]any
}

func (e *InvalidError) Error() string { return fmt.Sprintf("finding refused (%s)", e.Code) }

// NewNote returns the note that is stored for the given texts, or an
// InvalidError.
func NewNote(summary, body, ref string) (Note, error) {
	n := Note{Summary: strings.TrimSpace(summary), Body: body, Ref: strings.TrimSpace(ref)}
	invalid := func(data map[string]any) (Note, error) {
		return Note{}, &InvalidError{Code: policycode.ToolArgsInvalid, Data: data}
	}
	characters := utf8.RuneCountInString(n.Summary)
	switch {
	case n.Summary == "":
		return invalid(map[string]any{"field": "summary", "reason": "summary_required"})
	case characters > SummaryMaxChars:
		return invalid(map[string]any{"field": "summary", "reason": "summary_exceeds_320_characters", "maximum": SummaryMaxChars, "actual": characters, "unit": "characters"})
	case len(body) > BodyMaxBytes:
		return invalid(map[string]any{"field": "body", "reason": "body_exceeds_8192_bytes", "maximum": BodyMaxBytes, "actual": len(body), "unit": "bytes"})
	case len(n.Ref) > RefMaxBytes:
		return invalid(map[string]any{"field": "ref", "reason": "ref_exceeds_512_bytes", "maximum": RefMaxBytes, "actual": len(n.Ref), "unit": "bytes"})
	case n.Ref == "":
		return Note{}, &InvalidError{Code: policycode.FindingUngrounded, Data: map[string]any{"reason": "reference_required", "reference_required": true}}
	}
	return n, nil
}

// FormatFindingID returns the stable finding_id key for a session sequence.
func FormatFindingID(rootSession string, seq int64) string {
	return fmt.Sprintf("%s:%d", strings.TrimSpace(rootSession), seq)
}
