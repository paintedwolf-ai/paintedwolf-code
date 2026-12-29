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
	"github.com/lycaon/lycaon/internal/testdbseed"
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

func TestRecoveryAfterUnreadableMove(t *testing.T) {
	for _, endpoint := range []string{"source", "slot"} {
		t.Run(endpoint, func(t *testing.T) {
			s, p, root, _ := sourceMutationFixture(t)
			parent := filepath.Join(root, "sub")
			testutil.FailErr(t, "create parent", os.Mkdir(parent, 0o700))
			testutil.FailErr(t, "create source", os.WriteFile(filepath.Join(parent, "file"), []byte("original"), 0o600))
			removal := agentRemoval(t, p, "sub/file", "")
			removal.Record.OperationID = "pending-move"
			var slot string
			moves := 0
			s.Effects.relocate = func(from, to fseffect.Location, expected string) error {
				moves++
				if moves != 1 {
					t.Fatal("repeated the rename")
				}
				testutil.FailErr(t, "perform move", fseffect.RelocateGuarded(from, to, expected))
				slot = filepath.Join(to.Root, to.Rel)
				if endpoint == "slot" {
					parent = to.Root
				}
				testutil.FailErr(t, "hold endpoint", os.Rename(parent, parent+".held"))
				return os.Symlink(parent, parent)
			}
			checkPending := func(err error) {
				t.Helper()
				if !errors.Is(err, unix.ELOOP) || errors.Is(err, ErrSourceMutationDiverged) {
					t.Fatalf("unreadable %s classified as %v", endpoint, err)
				}
				row, ok, err := s.Journal.load(t.Context(), removal.Record.OperationID)
				testutil.FailErr(t, "read pending move", err)
				if !ok || row.Status != SourceMutationPrepared || row.Plan.NativeTrash == nil {
					t.Fatalf("lost pending move: %+v", row)
				}
				receipt := row.Plan.NativeTrash.Receipt
				if endpoint == "source" && (receipt.Path != slot || receipt.Identity != row.Plan.DeleteIdentity || !receipt.ValidForHost()) {
					t.Fatalf("lost proven receipt: %+v", receipt)
				}
				if endpoint == "slot" && receipt.Path != "" {
					t.Fatalf("invented receipt: %+v", receipt)
				}
			}
			for range 2 {
				_, err := s.RemoveEntry(t.Context(), removal)
				checkPending(err)
			}
			checkPending(s.Recover(t.Context()))
			testutil.FailErr(t, "remove loop", os.Remove(parent))
			testutil.FailErr(t, "restore endpoint", os.Rename(parent+".held", parent))
			if endpoint == "source" {
				// Lose access to the destination with a receipt already saved.
				parent = filepath.Dir(slot)
				testutil.FailErr(t, "hold destination", os.Rename(parent, parent+".held"))
				testutil.FailErr(t, "block destination", os.Symlink(parent, parent))
				_, err := s.RemoveEntry(t.Context(), removal)
				checkPending(err)
				checkPending(s.Recover(t.Context()))
				testutil.FailErr(t, "remove destination loop", os.Remove(parent))
				testutil.FailErr(t, "restore destination", os.Rename(parent+".held", parent))
			}
			testutil.FailErr(t, "recover published move", s.Recover(t.Context()))
			if moves != 1 {
				t.Fatalf("rename count = %d", moves)
			}
			s.Effects.relocate = fseffect.RelocateGuarded
			undoHistoryHead(t, s, p, removal.Record.OperationID)
			assertSourceHistoryFile(t, root, "sub/file", "original")
		})
	}
}

func TestRecoveryQuotaRechecksUnreadableSlot(t *testing.T) {
	for _, memory := range []bool{false, true} {
		t.Run(fmt.Sprint(memory), func(t *testing.T) {
			s, p, reclaim := movedQuotaFixture(t, memory)
			_, first := moveQuotaFile(t, s, p, "unreadable")
			root := t.TempDir()
			rootID := "second"
			if !memory {
				rootID = testdbseed.InsertProjectRoot(t, s.Journal.db, p.ID, root)
			}
			other := &Project{ID: p.ID, Roots: []Root{{ID: rootID, ProjectID: p.ID, Path: root}}}
			_, second := moveQuotaFile(t, s, other, "readable")
			s.History.SetRecoveryQuotaBytes(1)
			parent := filepath.Dir(first)
			testutil.FailErr(t, "hold first folder", os.Rename(parent, parent+".held"))
			testutil.FailErr(t, "block first lookup", os.Symlink(parent, parent))
			if err := reclaim(); !errors.Is(err, unix.ELOOP) {
				t.Fatalf("measurement failure not reported: %v", err)
			}
			assertSourceHistoryFile(t, parent+".held", filepath.Base(first), "unreadable")
			if _, err := os.Lstat(second); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("known over-budget entry not cleared: %v", err)
			}
			testutil.FailErr(t, "remove loop", os.Remove(parent))
			testutil.FailErr(t, "restore folder", os.Rename(parent+".held", parent))
			testutil.FailErr(t, "reclaim after repair", reclaim())
			if _, err := os.Lstat(first); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("recovered slot not measured again: %v", err)
			}
		})
	}
}

func TestRecoveryLeavesConsumedNameAlone(t *testing.T) {
	for _, memory := range []bool{false, true} {
		t.Run(fmt.Sprint(memory), func(t *testing.T) {
			s, p, reclaim := movedQuotaFixture(t, memory)
			id, slot := moveQuotaFile(t, s, p, "item")
			undoHistoryHead(t, s, p, id)
			parent := filepath.Dir(slot)
			testutil.FailErr(t, "hold recovery area", os.Rename(parent, parent+".held"))
			testutil.FailErr(t, "block lookup", os.Symlink(parent, parent))
			if recoveryMoveRecord(t, s, id).Plan.NativeTrash.Reclaimed {
				t.Error("undo marked the move as reclaimed")
			}
			testutil.FailErr(t, "ignore unreadable consumed name", reclaim())
			testutil.FailErr(t, "remove loop", os.Remove(parent))
			testutil.FailErr(t, "restore recovery area", os.Rename(parent+".held", parent))
			// The original was restored. A new link is not the consumed copy,
			// even if both now share a filesystem identity.
			testutil.FailErr(t, "create new link", os.Link(filepath.Join(p.Roots[0].Path, "item"), slot))
			testutil.FailErr(t, "ignore reused consumed name", reclaim())
			assertSourceHistoryFile(t, parent, filepath.Base(slot), "item")
			assertSourceHistoryFile(t, p.Roots[0].Path, "item", "item")
		})
	}
}

func TestRestoreUnreadableDestinationKeepsClaim(t *testing.T) {
	for _, memory := range []bool{false, true} {
		for _, status := range []SourceMutationStatus{SourceMutationPrepared, SourceMutationFileApplied} {
			t.Run(fmt.Sprintf("memory=%t/%s", memory, status), func(t *testing.T) {
				s, p, reclaim := movedQuotaFixture(t, memory)
				root := p.Roots[0].Path
				parent := filepath.Join(root, "folder")
				testutil.FailErr(t, "make parent", os.Mkdir(parent, 0o700))
				id, slot := moveQuotaFile(t, s, p, "folder/item")
				if status == SourceMutationPrepared {
					interruptRestore(t, s, p, "restore", SourceHistoryMutationRequest{ExpectedEntryID: id})
				} else {
					interruptAppliedRestore(t, s, p, id)
				}
				testutil.FailErr(t, "save parent", os.Rename(parent, parent+".saved"))
				testutil.FailErr(t, "make parent unreadable", os.Symlink(parent, parent))
				if err := s.Recover(t.Context()); !errors.Is(err, unix.ELOOP) || errors.Is(err, ErrSourceMutationDiverged) {
					t.Errorf("recovery after failed lookup = %v", err)
				}
				if got := recoveryMoveRecord(t, s, "restore").Status; got != status {
					t.Errorf("failed read changed %s to %s", status, got)
				}
				s.History.SetRecoveryQuotaBytes(1)
				testutil.FailErr(t, "respect held copy under quota", reclaim())
				if move := recoveryMoveRecord(t, s, id).Plan.NativeTrash; move.PuttingBack != "restore" || move.Reclaimed || move.PutBack {
					t.Fatalf("failed read settled move: %+v", move)
				}
				testutil.FailErr(t, "remove loop", os.Remove(parent))
				testutil.FailErr(t, "restore parent", os.Rename(parent+".saved", parent))
				testutil.FailErr(t, "recover with readable destination", s.Recover(t.Context()))
				if status == SourceMutationPrepared {
					assertSourceHistoryFile(t, filepath.Dir(slot), filepath.Base(slot), "folder/item")
					undoHistoryHead(t, s, p, id)
				}
				assertSourceHistoryFile(t, parent, "item", "folder/item")
			})
		}
	}
}
