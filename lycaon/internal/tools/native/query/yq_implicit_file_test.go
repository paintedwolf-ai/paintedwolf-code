package query

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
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
		operands, err := readOperands(t.Context(), bound, h.program.Paths)
		testutil.FailErr(t, "read operands", err)
		got := queryPathTargets(bound, operands)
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
	for _, tc := range []struct {
		name, operand string
		want          string
	}{
		{"refused", ".paintedwolf/recovery/entry", ""},
		{"unreadable", "." + strings.Repeat("a", 300), ""},
		{"loop", ".loop", ""},
		{"concealed", ".paintedwolf", ""},
		{"missing", ".answer", "42\n"},
		{"expression", ".answer + 1", "43\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, map[string]string{"input.yaml": original, ".paintedwolf/recovery/entry": "held"})
			if tc.name == "loop" {
				testutil.FailErr(t, "create loop", os.Symlink(tc.operand, filepath.Join(h.root, tc.operand)))
			}
			r := h.exec("", "yq", "-i", tc.operand, "input.yaml")
			got := h.disk("input.yaml")
			if tc.want != "" {
				r.expect(t, tc.name, "", 0)
				if got != tc.want {
					t.Fatalf("expression left %q, want %q", got, tc.want)
				}
				return
			}
			if got != original || r.result.Status == 0 || r.result.PublicationEligible || len(h.pins.pins[r.execution]) != 0 {
				t.Fatalf("next file=%q result=%+v err=%v", got, r.result, r.err)
			}
		})
	}
}
