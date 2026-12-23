package sourcenav

import (
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/guidance"
)

// The foreground budget is wall time, so these run on a controlled clock: how
// fast the machine parses is not what they check.
func TestReadContextSelectsQualifiedJSONKeyAndSuppressesTruncatedUnits(t *testing.T) {
	t.Run("selects_qualified_nested_key_over_bare_name", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			src := []byte("{\n  \"alpha\": {\n    \"nested\": {\n      \"v1\": 1,\n      \"v2\": 2\n    }\n  },\n  \"beta\": {\n    \"nested\": {\n      \"v1\": 3,\n      \"v2\": 4\n    }\n  }\n}\n")
			svc := NewService(nil, nil, nil)
			svc.BeginTurn("sess-qual", "turn-1")
			in := EvaluateInput{
				SessionID: "sess-qual",
				TurnID:    "turn-1",
				CallerID:  "caller-1",
				Observation: guidance.SourceNavObservation{
					Reads: []guidance.SourceNavReadWindow{{
						RootID:      "r1",
						ViewID:      "primary",
						Path:        "config.json",
						Revision:    "rev1",
						FirstLine:   4,
						LastLine:    5,
						SourceBytes: src,
					}},
				},
			}
			pending, ok := svc.Prepare(t.Context(), in)
			if !ok || !pending.HasNote() {
				t.Fatalf("expected read context note for nested JSON block, got ok=%v pending=%+v", ok, pending)
			}
			if pending.Note.Summary == "" || !containsString(pending.Note.Summary, "alpha.nested") {
				t.Fatalf("expected qualified 'alpha.nested' in summary, got %q", pending.Note.Summary)
			}
		})
	})

	t.Run("propagates_structural_unit_truncation_to_read_context", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			src := []byte("package p\nfunc target() {\n\ta := 1\n\tb := 2\n\tc := 3\n}\n")
			baseUnits := []guidance.SourceNavStructuralUnit{{
				Kind: "function", Name: "target", NameLine: 2, FirstLine: 2, LastLine: 6, StartByte: 10, EndByte: len(src) - 1, Named: true,
			}}

			svc := NewService(nil, nil, nil)
			svc.BeginTurn("sess-trunc", "turn-1")
			inNormal := EvaluateInput{
				SessionID: "sess-trunc",
				TurnID:    "turn-1",
				CallerID:  "caller-1",
				Observation: guidance.SourceNavObservation{
					Reads: []guidance.SourceNavReadWindow{{
						RootID: "r1", ViewID: "primary", Path: "a.go", Revision: "rev1",
						FirstLine: 3, LastLine: 4, SourceBytes: src,
						ParsedUnits: &guidance.SourceNavParsedUnits{
							RootID: "r1", ViewID: "primary", Path: "a.go", Revision: "rev1",
							Units: baseUnits, UnitsTruncated: false,
						},
					}},
				},
			}
			if p, ok := svc.Prepare(t.Context(), inNormal); !ok || !p.HasNote() {
				t.Fatalf("non-truncated units should emit read context note, got ok=%v pending=%+v", ok, p)
			}

			inTrunc := inNormal
			inTrunc.TurnID = "turn-2"
			svc.BeginTurn("sess-trunc", "turn-2")
			inTrunc.Observation.Reads = []guidance.SourceNavReadWindow{{
				RootID: "r1", ViewID: "primary", Path: "a.go", Revision: "rev1",
				FirstLine: 3, LastLine: 4, SourceBytes: src,
				ParsedUnits: &guidance.SourceNavParsedUnits{
					RootID: "r1", ViewID: "primary", Path: "a.go", Revision: "rev1",
					Units: baseUnits, UnitsTruncated: true,
				},
			}}
			if p, _ := svc.Prepare(t.Context(), inTrunc); p.HasNote() {
				t.Fatalf("truncated units must suppress read context note rather than risk wrong enclosing unit, got %+v", p.Note)
			}
		})
	})
}

func containsString(haystack, needle string) bool {
	return len(needle) == 0 || (len(haystack) >= len(needle) && indexString(haystack, needle) >= 0)
}

func indexString(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
