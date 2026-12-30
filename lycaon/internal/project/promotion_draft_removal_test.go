package project

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

// newCommittedSave stops a save right after its commit, with the draft still in
// its place or already moved aside, and returns where the draft is.
func newCommittedSave(t *testing.T, moved bool) (f *promotionCrashFixture, draft string) {
	t.Helper()
	f, reg := newPromotionCrashFixture(t)
	_, err := NewPromotionEngine(&promotionWrites{Registry: reg, around: at(string(PromotionCommitted), true, crash)}, nil).Run(t.Context(), f.projectID)
	if !errors.Is(err, errPromotionCrash) {
		t.Fatalf("run error = %v want crash", err)
	}
	if !moved {
		return f, f.source
	}
	draft = promotedDraftRemovalPath(f.source)
	testutil.FailErr(t, "move the draft aside", os.Rename(f.source, draft))
	return f, draft
}

func (f *promotionCrashFixture) leftover(t *testing.T) string {
	t.Helper()
	p, err := f.reopen(t).Get(t.Context(), f.projectID)
	testutil.FailErr(t, "read project", err)
	return p.LeftoverDraft
}

// Without the folder the save made, the draft may be the only copy.
func TestDraftStaysWhileTheSavedFolderIsNotThere(t *testing.T) {
	aside := func(f *promotionCrashFixture) string { return f.destination + ".aside" }
	putBack := func(f *promotionCrashFixture) func() error {
		return func() error {
			return errors.Join(os.RemoveAll(f.destination), os.Rename(aside(f), f.destination))
		}
	}
	for _, tc := range []struct {
		name string
		take func(f *promotionCrashFixture) (undo func() error, err error)
	}{
		{"gone", func(f *promotionCrashFixture) (func() error, error) {
			return putBack(f), os.Rename(f.destination, aside(f))
		}},
		{"a file in its place", func(f *promotionCrashFixture) (func() error, error) {
			return putBack(f), errors.Join(os.Rename(f.destination, aside(f)), os.WriteFile(f.destination, nil, 0o600))
		}},
		{"an empty folder in its place", func(f *promotionCrashFixture) (func() error, error) {
			return putBack(f), errors.Join(os.Rename(f.destination, aside(f)), os.Mkdir(f.destination, 0o700))
		}},
		{"another folder with files in its place", func(f *promotionCrashFixture) (func() error, error) {
			return putBack(f), errors.Join(
				os.Rename(f.destination, aside(f)), os.Mkdir(f.destination, 0o700),
				os.WriteFile(filepath.Join(f.destination, "theirs.txt"), []byte("theirs"), 0o600),
			)
		}},
		{"not readable", func(f *promotionCrashFixture) (func() error, error) {
			return func() error { return os.Chmod(f.destination, 0o700) }, os.Chmod(f.destination, 0)
		}},
		{"emptied", func(f *promotionCrashFixture) (func() error, error) {
			entries, err := os.ReadDir(f.destination)
			errs := []error{err, os.Mkdir(aside(f), 0o700)}
			for _, entry := range entries {
				errs = append(errs, os.Rename(filepath.Join(f.destination, entry.Name()), filepath.Join(aside(f), entry.Name())))
			}
			return func() error {
				var errs []error
				for _, entry := range entries {
					errs = append(errs, os.Rename(filepath.Join(aside(f), entry.Name()), filepath.Join(f.destination, entry.Name())))
				}
				return errors.Join(errs...)
			}, errors.Join(errs...)
		}},
	} {
		for _, moved := range []bool{false, true} {
			name := tc.name + "/draft in its place"
			if moved {
				name = tc.name + "/draft moved aside"
			}
			t.Run(name, func(t *testing.T) {
				f, draft := newCommittedSave(t, moved)
				undo, err := tc.take(f)
				t.Cleanup(func() { _ = undo() })
				testutil.FailErr(t, "take the saved folder away", err)
				for range 2 {
					_, err = f.recover(t)
					var stepErr *PromotionStepError
					if !errors.As(err, &stepErr) || stepErr.Code != PromotionRecoveryCleanupFailed {
						t.Errorf("recovery error = %v want %s", err, PromotionRecoveryCleanupFailed)
					}
				}
				if digest, err := workspace.TreeSHA256(t.Context(), draft); err != nil || digest != f.digest {
					t.Fatalf("the draft did not stay: digest %q err=%v", digest, err)
				}
				if got := f.leftover(t); !SamePath(got, draft) {
					t.Errorf("leftover draft = %q want %q", got, draft)
				}
				testutil.FailErr(t, "bring the saved folder back", undo())
				f.restart(t)
			})
		}
	}
}

// The moved draft is removed only as it was copied. Otherwise the save has
// ended and says where the rest is: the project works in its folder already.
func TestMovedDraftIsRemovedOnlyUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(draft string) error
	}{
		{"file changed", func(draft string) error {
			return os.WriteFile(filepath.Join(draft, "idea.txt"), []byte("later"), 0o600)
		}},
		{"file added", func(draft string) error {
			return os.WriteFile(filepath.Join(draft, "notes", "later.md"), []byte("later"), 0o600)
		}},
		{"file replaced by a link", func(draft string) error {
			path := filepath.Join(draft, "idea.txt")
			return errors.Join(os.Remove(path), os.Symlink("notes/a.md", path))
		}},
		{"half of it gone", func(draft string) error {
			return os.RemoveAll(filepath.Join(draft, "notes"))
		}},
		{"replaced by a link to a folder", func(draft string) error {
			return errors.Join(os.Rename(draft, draft+".theirs"), os.Symlink(draft+".theirs", draft))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, draft := newCommittedSave(t, true)
			testutil.FailErr(t, "change the draft", tc.change(draft))
			before, err := workspace.TreeSHA256(t.Context(), draft)
			testutil.FailErr(t, "hash the changed draft", err)
			p, err := f.recover(t)
			testutil.FailErr(t, "finish the save", err)
			f.requireInstalled(t, p)
			if after, err := workspace.TreeSHA256(t.Context(), draft); err != nil || after != before {
				t.Fatalf("the changed draft was touched: digest %q want %q err=%v", after, before, err)
			}
			if got := f.leftover(t); !SamePath(got, draft) {
				t.Fatalf("leftover draft = %q want %q", got, draft)
			}
			testutil.FailErr(t, "take the rest away", os.RemoveAll(draft))
			if got := f.leftover(t); got != "" {
				t.Fatalf("leftover draft = %q after it was taken away", got)
			}
		})
	}
	t.Run("not changed", func(t *testing.T) {
		f, _ := newCommittedSave(t, true)
		f.restart(t)
	})
}

func TestRemoveUnchangedDraftReportsDisplacedFile(t *testing.T) {
	f, draft := newCommittedSave(t, true)
	reg := f.reopen(t)
	promotion, err := reg.GetPromotion(t.Context(), f.projectID)
	testutil.FailErr(t, "read promotion", err)

	tree, err := inspectPromotionTree(t.Context(), draft)
	testutil.FailErr(t, "inspect moved draft", err)
	entries := map[string]fseffect.TreeEntry{".": {Rel: ".", Kind: "dir", Mode: tree.RootMode}}
	originals := make(map[string]os.FileInfo)
	for _, entry := range tree.Entries {
		entries[entry.Rel] = entry
		if entry.Kind == "file" {
			info, err := os.Lstat(filepath.Join(draft, entry.Rel))
			testutil.FailErr(t, "identify original draft file", err)
			originals[entry.Rel] = info
		}
	}

	var original, displaced string
	engine := NewPromotionEngine(reg, nil)
	engine.stageHooks = &stageTestHooks{removeTree: func(stagePath string) error {
		removal := fseffect.TreeRemoval{
			Entries: entries,
			VerifyBeforeUnlink: func(rel string, entry fseffect.TreeEntry) error {
				if entry.Kind != "file" {
					return nil
				}
				// The original is already staged. Occupy its old name before rollback.
				original = filepath.Join(stagePath, rel)
				siblings, err := os.ReadDir(filepath.Dir(original))
				testutil.FailErr(t, "find staged draft file", err)
				for _, sibling := range siblings {
					info, err := sibling.Info()
					testutil.FailErr(t, "identify staged file", err)
					if os.SameFile(originals[rel], info) {
						displaced = filepath.Join(filepath.Dir(original), sibling.Name())
					}
				}
				if displaced == "" || displaced == original {
					t.Fatalf("draft file %q was not staged separately: %q", original, displaced)
				}
				testutil.FailErr(t, "occupy original name", os.WriteFile(original, []byte("occupant"), 0o600))
				return fseffect.ErrPostcondition
			},
		}
		return removal.Remove(fseffect.PathLocation(stagePath), tree.identity)
	}}

	gone, err := engine.removeUnchangedDraft(t.Context(), promotion, draft)
	if gone || displaced == "" {
		t.Fatalf("draft removal: gone=%v displaced=%q err=%v", gone, displaced, err)
	}
	if body, readErr := os.ReadFile(original); readErr != nil || string(body) != "occupant" {
		t.Fatalf("replacement at %q: %q, %v", original, body, readErr)
	}
	rel, relErr := filepath.Rel(draft, original)
	testutil.FailErr(t, "locate saved counterpart", relErr)
	saved, readErr := os.ReadFile(filepath.Join(f.destination, rel))
	testutil.FailErr(t, "read saved counterpart", readErr)
	if body, readErr := os.ReadFile(displaced); readErr != nil || string(body) != string(saved) {
		t.Fatalf("displaced draft at %q: %q, %v, want %q", displaced, body, readErr, saved)
	}
	if !errors.Is(err, ErrPromotionCleanupFailed) || !errors.Is(err, os.ErrExist) || !strings.Contains(err.Error(), filepath.Base(displaced)) {
		t.Fatalf("removal error = %v, want cleanup conflict reporting %q", err, displaced)
	}
}

// A program that still has a file of the draft open writes to it wherever the
// draft is.
func TestWriteThroughAnOpenFileKeepsTheMovedDraft(t *testing.T) {
	f, reg := newPromotionCrashFixture(t)
	open, err := os.OpenFile(filepath.Join(f.source, "idea.txt"), os.O_WRONLY|os.O_APPEND, 0)
	testutil.FailErr(t, "open a file of the draft", err)
	t.Cleanup(func() { _ = open.Close() })
	_, err = NewPromotionEngine(&promotionWrites{Registry: reg, around: at(string(PromotionCommitted), true, crash)}, nil).Run(t.Context(), f.projectID)
	if !errors.Is(err, errPromotionCrash) {
		t.Fatalf("run error = %v want crash", err)
	}
	draft := promotedDraftRemovalPath(f.source)
	testutil.FailErr(t, "move the draft aside", os.Rename(f.source, draft))
	_, err = open.WriteString(" and more")
	testutil.FailErr(t, "write through the open file", err)
	_, err = f.recover(t)
	testutil.FailErr(t, "finish the save", err)
	if got, err := os.ReadFile(filepath.Join(draft, "idea.txt")); err != nil || string(got) != "idea and more" {
		t.Fatalf("written file = %q err=%v", got, err)
	}
	if got := f.leftover(t); !SamePath(got, draft) {
		t.Fatalf("leftover draft = %q want %q", got, draft)
	}
}

// A draft changed in its place after it was copied stays there.
func TestChangedDraftStaysInItsPlace(t *testing.T) {
	f, draft := newCommittedSave(t, false)
	later := filepath.Join(draft, "later.txt")
	testutil.FailErr(t, "save into the draft", os.WriteFile(later, []byte("later"), 0o600))
	p, err := f.recover(t)
	testutil.FailErr(t, "finish the save", err)
	f.requireInstalled(t, p)
	if got, err := os.ReadFile(later); err != nil || string(got) != "later" {
		t.Fatalf("saved file = %q err=%v", got, err)
	}
	if got := f.leftover(t); !SamePath(got, draft) {
		t.Fatalf("leftover draft = %q want %q", got, draft)
	}
}
