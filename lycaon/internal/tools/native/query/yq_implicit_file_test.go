package query

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
)

// yq's file-or-expression decision runs before admission: a bare operand
// inside the roots is a file only when it is one there, and an operand that
// resolves beyond them is a file for admission to review, not inspected. Once
// the first operand is a file, every operand is.
func TestYqImplicitFileDecisionStaysInsideAuthority(t *testing.T) {
	h := newHarness(t, map[string]string{"config.yaml": "a: 1\n"})
	for words, want := range map[string][]commandprogram.PathTarget{
		"config.yaml":               {{Path: "config.yaml"}},
		".a":                        nil,
		"sub/../../outside.yaml .a": {{Path: "sub/../../outside.yaml"}, {Path: ".a"}},
	} {
		argv := commandprogram.Fields{{Value: "yq"}}
		for _, word := range strings.Fields(words) {
			argv = append(argv, commandprogram.Field{Value: word})
		}
		bound, err := (commandprogram.CatalogBinder{}).Bind(h.owners.specs["yq"], argv)
		if err != nil {
			t.Fatalf("%s: bind: %v", words, err)
		}
		got := queryPathTargets(bound, readOperands(t.Context(), bound, h.program.Paths))
		if len(got) == 0 {
			got = nil
		}
		if !slices.Equal(got, want) {
			t.Errorf("yq %s: targets %+v, want %+v", words, got, want)
		}
	}
}

func TestYqInPlaceKeepsNextFileAfterFailedLookup(t *testing.T) {
	const original = "answer: 42\nother: keep\n"
	for _, tc := range []struct{ name, operand string }{
		{"concealed", ".paintedwolf"},
		{"unreadable", "." + strings.Repeat("a", 300)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, map[string]string{"input.yaml": original, ".paintedwolf/recovery/entry": "held"})
			r := h.exec("", "yq", "-i", tc.operand, "input.yaml")
			if got := h.disk("input.yaml"); got != original || r.result.Status == 0 || r.result.PublicationEligible || len(h.pins.pins[r.execution]) != 0 {
				t.Fatalf("next file=%q result=%+v err=%v", got, r.result, r.err)
			}
			h.exec("", "yq", "-i", ".answer", "input.yaml").expect(t, "missing file is an expression", "", 0)
			if got := h.disk("input.yaml"); got != "42\n" {
				t.Fatalf("ordinary expression left %q", got)
			}
		})
	}
}
