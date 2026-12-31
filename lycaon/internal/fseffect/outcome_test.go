//go:build darwin || linux

package fseffect

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// The error of a removal says whether the file is still in its place, also when
// somebody else has put another there.
func TestARefusedRemovalSaysWhatBecameOfTheFile(t *testing.T) {
	refused := errors.New("changed after review")
	for name, test := range map[string]struct {
		replaced bool
		want     Outcome
	}{"put back": {false, NotMade}, "its place was taken": {true, PerhapsMade}} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			file := filepath.Join(root, "file")
			testutil.FailErr(t, "write the file", os.WriteFile(file, []byte("old"), 0o600))
			_, err := Remove(RemoveRequest{Location: Location{Root: root, Rel: "file"}, Kind: RemoveFile, BeforeCommit: func(Target) error {
				if test.replaced {
					testutil.FailErr(t, "take its place", os.WriteFile(file, []byte("new"), 0o600))
				}
				return refused
			}})
			if !errors.Is(err, refused) || OutcomeOf(err) != test.want {
				t.Fatalf("removal = %v, outcome %d, want %d", err, OutcomeOf(err), test.want)
			}
		})
	}
}
