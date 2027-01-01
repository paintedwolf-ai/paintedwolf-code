package commandprogram

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A command knows how the program set each variable the command receives, as it
// was written: a value may be a secret.
func TestACommandKnowsHowItsVariablesWereSet(t *testing.T) {
	for program, want := range map[string]string{
		"basename x":                                "",
		"A=1; basename x":                           "",
		"export A=1; basename x":                    "A=1",
		"A=1; export A; basename x":                 "A=1",
		"B=2; export A=$B; basename x":              "A=$B",
		"export B=2 A=1; basename x":                "A=1 B=2",
		"export A=1; A=2; basename x":               "A=2",
		"export A=1; A+=2; basename x":              "A+=2",
		"export A=1; unset A; basename x":           "",
		"export A=1; A=2 basename x":                "",
		"export A=1; ( basename x )":                "A=1",
		"export A=1; echo $(basename x)":            "A=1",
		"f() { basename x; }; A=1 f":                "A=1",
		"f() { ( basename x ); }; A=1 f":            "A=1",
		"P=A=1; export \"$P\"; basename x":          "A=",
		"export A; for A in 1; do basename x; done": "A=",
		"export A=1; if true; then basename x; fi":  "A=1",
	} {
		t.Run(program, func(t *testing.T) {
			f := newEvalFixture(t)
			_, err := f.run(t, t.Context(), program)
			testutil.FailErr(t, "run program", err)
			if got := f.log.find(t, "basename").exported; got != want {
				t.Errorf("basename knows %q, want %q", got, want)
			}
		})
	}
}
