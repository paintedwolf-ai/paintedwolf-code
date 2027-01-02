package sedscript

import (
	"io"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textsearch"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// A miss says how much of the input the script's expressions saw.
func TestSearchSaysWhatTheExpressionsSaw(t *testing.T) {
	posix, err := textsearch.NewPOSIXEngine()
	testutil.FailErr(t, "open the engine", err)
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "read the limits", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "open the memory", err)
	all, part, reworked := Search{Missed: true}, Search{Missed: true, Part: true}, Search{Missed: true, Reworked: true}
	for script, want := range map[string]Search{
		"s/two/new/":               {},
		"2d":                       {},
		"9s/none/new/":             {},
		"/two/s/none/new/":         {},
		"s/none/new/":              all,
		"/none/,/two/d":            all,
		"1,3s/none/new/":           all,
		"2s/three/new/":            part,
		"$s/one/new/":              part,
		"s/none/new/;2s/three/x/":  part,
		"1d;s/one/new/":            part,
		"n;s/one/new/":             part,
		":a;N;$!ba;s/none/new/":    all,
		"$!N;s/none/new/;P;D":      all,
		"y/o/0/;s/one/new/":        reworked,
		"H;$!d;x;s/none/new/":      reworked,
		"2y/w/v/;s/two/new/":       reworked,
		"2y/w/v/;s/two/x/;1s/t/x/": {Missed: true, Part: true, Reworked: true},
	} {
		program, err := Parse(t.Context(), memory, script, false, engine{posix})
		testutil.FailErr(t, "parse "+script, err)
		machine, err := NewMachine(t.Context(), program, Config{Delimiter: '\n', SpaceLimit: 1 << 10, StepLimit: 100, Stdout: io.Discard})
		testutil.FailErr(t, "bind "+script, err)
		_, err = machine.Stream(&lines{text: "one\ntwo\nthree\n", delimiter: '\n'}, io.Discard)
		testutil.FailErr(t, "run "+script, err)
		if got := machine.Search(); got != want {
			t.Errorf("%s: %+v, want %+v", script, got, want)
		}
		program.Close()
	}
}
