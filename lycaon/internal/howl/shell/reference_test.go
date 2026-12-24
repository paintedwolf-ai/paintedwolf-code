package shell

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell/testdata"
)

// Captured from the pinned stock executable by testdata/reference.py.
// Every byte came from the reference, including line endings and headers.
func TestReferenceCLI(t *testing.T) {
	stock.Compare(t, func(t *testing.T, entry stock.Trial) {
		host := fixtureHost(t)
		args := append(slices.Clone(entry.Flags), mainPath)
		var stdout, stderr bytes.Buffer
		in := Invocation{Args: args, Stdout: &stdout, Stderr: &stderr, Broker: host, Budget: host}
		if entry.Stdin {
			in.Stdin = strings.NewReader(entry.SQL)
		} else {
			in.Args = append(in.Args, entry.SQL)
		}
		before := slices.Clone(in.Args)
		result, err := Run(t.Context(), in)
		if !slices.Equal(before, in.Args) {
			t.Error("input argv changed")
		}
		if stdout.String() != entry.Out || result.Status != entry.Status || (stderr.Len() != 0) != entry.Diagnostic || (err != nil) != entry.Diagnostic {
			t.Errorf("got stdout %q status %d stderr %q err %v, expected %q status %d diagnostic %t", stdout.String(), result.Status, stderr.String(), err, entry.Out, entry.Status, entry.Diagnostic)
		}
	})
}
