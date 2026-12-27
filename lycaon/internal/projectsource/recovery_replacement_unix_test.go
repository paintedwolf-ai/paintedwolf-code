//go:build darwin || linux

package projectsource

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestRecoveryRefusesMovedReplacement(t *testing.T) {
	for _, flushFailed := range []bool{true, false} {
		for _, kind := range []string{"file", "link", "folder", "pipe"} {
			for _, occupied := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/occupied=%t/flushFailed=%t", kind, occupied, flushFailed), func(t *testing.T) {
					s, p, root, _ := sourceMutationFixture(t)
					path := filepath.Join(root, "selected")
					testutil.FailErr(t, "seed selection", os.WriteFile(path, []byte("selected"), 0600))
					removal := agentRemoval(t, p, "selected", "")
					var replacement, held string
					s.Effects.relocate = func(from, to fseffect.Location, expected string) error {
						if held != "" {
							return fseffect.RelocateGuarded(from, to, expected)
						}
						held = filepath.Join(to.Root, to.Rel)
						testutil.FailErr(t, "move selection out of the way", os.Rename(path, path+".saved"))
						var err error
						switch kind {
						case "file":
							err = os.WriteFile(path, []byte("other"), 0600)
						case "folder":
							err = os.Mkdir(path, 0700)
						case "link":
							err = os.Symlink("selected.saved", path)
						case "pipe":
							err = unix.Mkfifo(path, 0600)
						}
						testutil.FailErr(t, "install replacement", err)
						replacement, err = fspath.EntryIdentity(path)
						testutil.FailErr(t, "observe replacement", err)
						testutil.FailErr(t, "simulate arrival after the last identity check", os.Rename(path, held))
						if occupied {
							testutil.FailErr(t, "occupy source again", os.WriteFile(path, []byte("new"), 0600))
						}
						if flushFailed {
							return &fseffect.PublicationError{Result: fseffect.Result{Publication: fseffect.PublicationReplaced}, Cause: unix.EIO}
						}
						return nil
					}
					id, err := s.RemoveEntry(t.Context(), removal)
					if held == "" || !errors.Is(err, ErrSourceMutationDiverged) {
						t.Fatalf("move to %q: %v", held, err)
					}
					row, found, readErr := s.Journal.load(t.Context(), id)
					testutil.FailErr(t, "load attempt", readErr)
					if !found || nativeTrashReceiptRecorded(&row.Plan) || row.Status == SourceMutationCommitted {
						t.Errorf("wrong entry recorded: %+v", row)
					}
					kept := path
					if occupied {
						kept = held
						if !strings.Contains(err.Error(), held) {
							t.Errorf("missing retained location: %v", err)
						}
						got, readErr := os.ReadFile(path)
						testutil.FailErr(t, "read new occupant", readErr)
						if string(got) != "new" {
							t.Fatal("overwrote new arrival")
						}
					}
					testutil.FailErr(t, "resume and reclaim after interrupted move", s.Recover(t.Context()))
					if occupied {
						occupant, err := os.ReadFile(path)
						testutil.FailErr(t, "read source after reclamation", err)
						if string(occupant) != "new" {
							t.Fatalf("reclamation replaced source with %q", occupant)
						}
					}
					actual, readErr := fspath.EntryIdentity(kept)
					testutil.FailErr(t, "identify preserved replacement", readErr)
					if actual != replacement {
						t.Fatalf("preserved %q, wanted %q", actual, replacement)
					}
				})
			}
		}
	}
}
