package commandsurface

import (
	"strings"
	"testing"
)

// Where typing is cut into calls never changes what the terminal is known to
// hold.
func TestTypedLineIsTheSameHoweverItIsCut(t *testing.T) {
	t.Parallel()
	pieces := []string{"rm x", " ", "'", `"`, `\`, "\n", "{Enter}", "{Tab}", "{Up}", "{Backspace}", "{Ctrl-W}", "{Ctrl-U}", "{Ctrl-O}", "{Ctrl-C}"}
	for _, a := range pieces {
		for _, b := range pieces {
			for _, c := range pieces {
				for _, d := range pieces {
					whole := TypedLine{}.Type(a + b + c + d)
					cut := TypedLine{}.Type(a).Type(b).Type(c).Type(d)
					if whole != cut {
						t.Fatalf("%q in one call holds %+v, in four %+v", a+b+c+d, whole, cut)
					}
				}
			}
		}
	}
}

// Text that no Enter has ended is always held, or refused as too long; it is
// never forgotten.
func TestUnfinishedTextIsHeldOrTooLong(t *testing.T) {
	t.Parallel()
	for _, filler := range []string{"\\\n", "x", "x \\\n"} {
		line := TypedLine{}.Type("rm " + strings.Repeat(filler, MaxTypedCommandBytes))
		if !strings.HasPrefix(line.Before+line.Text, "rm ") || !line.TooLong() {
			t.Errorf("a command continued with %q is neither held nor too long", filler)
		}
	}
	quoted := TypedLine{}.Type("echo '" + strings.Repeat("x\n", MaxTypedCommandBytes))
	if quoted.TooLong() || !strings.HasPrefix(quoted.Before, "'") {
		t.Errorf("a long quoted text holds %d bytes starting %q", len(quoted.Before), quoted.Before[:min(len(quoted.Before), 8)])
	}
}
