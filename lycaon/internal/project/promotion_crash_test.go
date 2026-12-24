package project

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

var errPromotionCrash = errors.New("process stopped")

// promotionWrites calls around on both sides of every durable promotion write.
// An error before a write prevents it; an error after leaves it in the store.
type promotionWrites struct {
	Registry
	around func(write string, done bool) error
}

func (r *promotionWrites) write(name string, write func() error) error {
	if err := r.around(name, false); err != nil {
		return err
	}
	if err := write(); err != nil {
		return err
	}
	return r.around(name, true)
}

func (r *promotionWrites) AdvancePromotion(ctx context.Context, id string, from, to PromotionPhase, source, manifest string, code PromotionRecoveryCode) (*Promotion, error) {
	name := string(to)
	if from == to {
		name = writeStopped
	}
	var out *Promotion
	err := r.write(name, func() (err error) {
		out, err = r.Registry.AdvancePromotion(ctx, id, from, to, source, manifest, code)
		return err
	})
	return out, err
}

func (r *promotionWrites) CommitPromotion(ctx context.Context, id string) (*Project, error) {
	var out *Project
	err := r.write(string(PromotionCommitted), func() (err error) {
		out, err = r.Registry.CommitPromotion(ctx, id)
		return err
	})
	return out, err
}

const (
	writeDraftIdentity = "draft identity"
	writeDraftMoved    = "draft moved"
	writeIntentDeleted = "intent deleted"
	writeStopped       = "stopped step"
)

func (r *promotionWrites) RecordPromotionDraftIdentity(ctx context.Context, id, identity string) error {
	return r.write(writeDraftIdentity, func() error { return r.Registry.RecordPromotionDraftIdentity(ctx, id, identity) })
}

func (r *promotionWrites) MarkPromotionDraftMoved(ctx context.Context, id string) error {
	return r.write(writeDraftMoved, func() error { return r.Registry.MarkPromotionDraftMoved(ctx, id) })
}

func (r *promotionWrites) DeletePromotion(ctx context.Context, id string) error {
	return r.write(writeIntentDeleted, func() error { return r.Registry.DeletePromotion(ctx, id) })
}

// at returns an around function that calls act on one side of one write.
func at(write string, done bool, act func() error) func(string, bool) error {
	return func(name string, isDone bool) error {
		if name == write && isDone == done {
			return act()
		}
		return nil
	}
}

func crash() error { return errPromotionCrash }

// forEachPromotionWrite runs body for both sides of every durable write a
// promotion makes, in the order it makes them.
func forEachPromotionWrite(t *testing.T, body func(t *testing.T, write string, done bool)) {
	t.Helper()
	type side struct {
		write string
		done  bool
	}
	var sides []side
	f, reg := newPromotionCrashFixture(t)
	_, err := NewPromotionEngine(&promotionWrites{Registry: reg, around: func(write string, done bool) error {
		sides = append(sides, side{write, done})
		return nil
	}}, nil).Run(t.Context(), f.projectID)
	testutil.FailErr(t, "list the durable writes", err)
	for _, s := range sides {
		position := "before"
		if s.done {
			position = "after"
		}
		t.Run(position+" "+s.write, func(t *testing.T) { body(t, s.write, s.done) })
	}
}

type promotionCrashFixture struct {
	dbPath      string
	store       *db.Store
	projectID   string
	source      string
	destination string
	digest      string
}

func (f *promotionCrashFixture) reopen(t *testing.T) *SQLRegistry {
	t.Helper()
	if f.store != nil {
		testutil.FailErr(t, "close prior store", f.store.Close())
		f.store = nil
	}
	f.store = testdbfixture.OpenPath(t, f.dbPath)
	return NewSQLRegistry(f.store)
}

func newPromotionCrashFixture(t *testing.T) (*promotionCrashFixture, *SQLRegistry) {
	t.Helper()
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := t.Context()
	f := &promotionCrashFixture{dbPath: filepath.Join(t.TempDir(), "store.db"), destination: t.TempDir()}
	f.store = testdbfixture.OpenPath(t, f.dbPath)
	reg := NewSQLRegistry(f.store)
	p, err := reg.Create(ctx, CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	f.projectID, f.source = p.ID, p.Roots[0].Path
	testutil.FailErr(t, "write nested draft folder", os.MkdirAll(filepath.Join(f.source, "notes", "deep"), 0o700))
	for name, body := range map[string]string{"idea.txt": "idea", "notes/a.md": "a", "notes/deep/b.md": "b"} {
		testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(f.source, name), []byte(body), 0o600))
	}
	f.digest, err = workspace.TreeSHA256(ctx, f.source)
	testutil.FailErr(t, "hash draft", err)
	_, err = NewPromotionEngine(reg, nil).Create(ctx, p.ID, f.destination, false)
	testutil.FailErr(t, "create promotion", err)
	return f, reg
}

// recover reopens the store and resumes every durable intent, as boot does.
func (f *promotionCrashFixture) recover(t *testing.T) (*Project, error) {
	t.Helper()
	reg := f.reopen(t)
	promotions, err := reg.ListPromotions(t.Context())
	testutil.FailErr(t, "list promotions", err)
	for _, promotion := range promotions {
		if _, err := NewPromotionEngine(reg, nil).Run(t.Context(), promotion.ProjectID); err != nil {
			return nil, err
		}
	}
	p, err := reg.Get(t.Context(), f.projectID)
	testutil.FailErr(t, "read project", err)
	return p, nil
}

// restart recovers the promotion and checks that it finished with nothing left behind.
func (f *promotionCrashFixture) restart(t *testing.T) {
	t.Helper()
	p, err := f.recover(t)
	testutil.FailErr(t, "recover promotion", err)
	f.requireInstalled(t, p)
	stage, reservation := promotionPaths(f.projectID, f.destination)
	for _, leftover := range []string{f.source, promotedDraftRemovalPath(f.source), stage, reservation} {
		if _, err := os.Lstat(leftover); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s remains after recovery: %v", leftover, err)
		}
	}
	if p.LeftoverDraft != "" {
		t.Fatalf("leftover draft = %q want none", p.LeftoverDraft)
	}
}

func (f *promotionCrashFixture) requireInstalled(t *testing.T, p *Project) {
	t.Helper()
	if p.IsDraft || p.Promotion != nil || len(p.Roots) != 1 || !SamePath(p.Roots[0].Path, f.destination) {
		t.Fatalf("recovered project = %#v", p)
	}
	installed, err := workspace.TreeSHA256(t.Context(), f.destination)
	testutil.FailErr(t, "hash destination", err)
	if installed != f.digest {
		t.Fatalf("destination digest = %s want %s", installed, f.digest)
	}
}

func TestPromotionRestartsAfterCrashOnEitherSideOfEveryDurableWrite(t *testing.T) {
	forEachPromotionWrite(t, func(t *testing.T, write string, done bool) {
		f, reg := newPromotionCrashFixture(t)
		_, err := NewPromotionEngine(&promotionWrites{Registry: reg, around: at(write, done, crash)}, nil).Run(t.Context(), f.projectID)
		if !errors.Is(err, errPromotionCrash) {
			t.Fatalf("run error = %v want crash", err)
		}
		f.restart(t)
	})
}

func TestPromotionRestartsFromAPartlyDeletedDraft(t *testing.T) {
	for deleted := 1; ; deleted++ {
		f, reg := newPromotionCrashFixture(t)
		_, err := NewPromotionEngine(&promotionWrites{Registry: reg, around: at(writeDraftMoved, true, crash)}, nil).Run(t.Context(), f.projectID)
		if !errors.Is(err, errPromotionCrash) {
			t.Fatalf("run error = %v want crash", err)
		}
		var entries []string
		testutil.FailErr(t, "list the moved draft", filepath.WalkDir(promotedDraftRemovalPath(f.source), func(path string, _ fs.DirEntry, err error) error {
			entries = append(entries, path)
			return err
		}))
		slices.Reverse(entries)
		if deleted >= len(entries) {
			return
		}
		for _, entry := range entries[:deleted] {
			testutil.FailErr(t, "delete "+entry, os.Remove(entry))
		}
		f.restart(t)
	}
}

// Once the draft has moved away, whatever appears in its old place belongs to
// whoever put it there.
func TestPromotionKeepsAndReportsFilesPutAtTheOldDraftPlace(t *testing.T) {
	covered := 0
	forEachPromotionWrite(t, func(t *testing.T, write string, done bool) {
		for _, stops := range []bool{true, false} {
			f, reg := newPromotionCrashFixture(t)
			theirs := filepath.Join(f.source, "theirs.txt")
			moved := false
			p, err := NewPromotionEngine(&promotionWrites{Registry: reg, around: at(write, done, func() error {
				if _, err := os.Lstat(f.source); !errors.Is(err, os.ErrNotExist) {
					return err
				}
				moved = true
				if err := errors.Join(os.Mkdir(f.source, 0o700), os.WriteFile(theirs, []byte("theirs"), 0o600)); err != nil {
					return err
				}
				if stops {
					return errPromotionCrash
				}
				return nil
			})}, nil).Run(t.Context(), f.projectID)
			if !moved {
				testutil.FailErr(t, "run promotion", err)
				return
			}
			covered++
			if stops {
				p, err = f.recover(t)
			}
			testutil.FailErr(t, "finish promotion", err)
			f.requireInstalled(t, p)
			if got, err := os.ReadFile(theirs); err != nil || string(got) != "theirs" {
				t.Fatalf("their file = %q err=%v", got, err)
			}

			reg = f.reopen(t)
			requireReported := func(want bool) {
				t.Helper()
				one, err := reg.Get(t.Context(), f.projectID)
				testutil.FailErr(t, "read project", err)
				all, err := reg.List(t.Context())
				testutil.FailErr(t, "list projects", err)
				for _, p := range []Project{*one, all[0]} {
					if got := p.LeftoverDraft; (got != "") != want || want && !SamePath(got, f.source) {
						t.Fatalf("leftover draft = %q want reported=%t at %q", got, want, f.source)
					}
				}
			}
			requireReported(true)
			for _, unreadable := range []string{f.source, filepath.Dir(f.source)} {
				testutil.FailErr(t, "make "+unreadable+" unreadable", os.Chmod(unreadable, 0))
				one, err := reg.Get(t.Context(), f.projectID)
				testutil.FailErr(t, "restore "+unreadable, os.Chmod(unreadable, 0o700))
				testutil.FailErr(t, "read project", err)
				if one.LeftoverDraft == "" {
					t.Fatalf("their files are not reported while %s cannot be read", unreadable)
				}
			}
			testutil.FailErr(t, "take their file away", os.Remove(theirs))
			requireReported(false)
		}
	})
	if covered == 0 {
		t.Fatal("no durable write happened with the draft moved away")
	}
}

// Every reason a promotion stops for is recorded by its code and touches nothing:
// resolve fails when what it takes away is gone, and restart when the draft lost a file.
func TestStoppedPromotionKeepsFilesAndGoesOnOnceTheReasonIsGone(t *testing.T) {
	write := func(path, body string) error { return os.WriteFile(path, []byte(body), 0o600) }
	for _, tc := range []struct {
		name  string
		write string
		// interfere makes the step after the write stop and returns how the person resolves it.
		interfere func(f *promotionCrashFixture) (resolve func() error, err error)
		phase     PromotionPhase
		code      PromotionRecoveryCode
	}{
		{
			name: "files in the chosen folder", write: string(PromotionStaged),
			phase: PromotionStaged, code: PromotionRecoveryDestinationNotEmpty,
			interfere: func(f *promotionCrashFixture) (func() error, error) {
				path := filepath.Join(f.destination, "theirs.txt")
				return func() error { return os.Remove(path) }, write(path, "theirs")
			},
		},
		{
			name: "staged copy changed", write: string(PromotionStaged),
			phase: PromotionStaged, code: PromotionRecoveryStepFailed,
			interfere: func(f *promotionCrashFixture) (func() error, error) {
				stage, _ := promotionPaths(f.projectID, f.destination)
				path := filepath.Join(stage, "added.txt")
				return func() error { return os.Remove(path) }, write(path, "added")
			},
		},
		{
			name: "draft changed after it was copied", write: string(PromotionCommitted),
			phase: PromotionCommitted, code: PromotionRecoveryDraftChanged,
			interfere: func(f *promotionCrashFixture) (func() error, error) {
				path := filepath.Join(f.source, "later.txt")
				return func() error { return os.Remove(path) }, write(path, "later")
			},
		},
		{
			name: "a file is saved into the draft just before it is moved", write: writeDraftIdentity,
			phase: PromotionCommitted, code: PromotionRecoveryDraftChanged,
			interfere: func(f *promotionCrashFixture) (func() error, error) {
				path := filepath.Join(f.source, "later.txt")
				return func() error { return os.Remove(path) }, write(path, "later")
			},
		},
		{
			name: "a draft subfolder becomes unreadable just before it is moved", write: writeDraftIdentity,
			phase: PromotionCommitted, code: PromotionRecoveryCleanupFailed,
			interfere: func(f *promotionCrashFixture) (func() error, error) {
				path := filepath.Join(f.source, "notes", "deep")
				return func() error { return os.Chmod(path, 0o700) }, os.Chmod(path, 0o300)
			},
		},
		{
			name: "drafts folder is read-only", write: string(PromotionCommitted),
			phase: PromotionCommitted, code: PromotionRecoveryCleanupFailed,
			interfere: func(f *promotionCrashFixture) (func() error, error) {
				parent := filepath.Dir(f.source)
				return func() error { return os.Chmod(parent, 0o700) }, os.Chmod(parent, 0o500)
			},
		},
		{
			name: "a subfolder of the moved draft cannot be read", write: writeDraftMoved,
			phase: PromotionCommitted, code: PromotionRecoveryCleanupFailed,
			interfere: func(f *promotionCrashFixture) (func() error, error) {
				path := filepath.Join(promotedDraftRemovalPath(f.source), "notes", "deep")
				return func() error { return os.Chmod(path, 0o700) }, os.Chmod(path, 0o300)
			},
		},
		{
			name: "a file at the removal path", write: string(PromotionCommitted),
			phase: PromotionCommitted, code: PromotionRecoveryRemovalConflict,
			interfere: func(f *promotionCrashFixture) (func() error, error) {
				removal := promotedDraftRemovalPath(f.source)
				return func() error { return os.Remove(removal) }, write(removal, "theirs")
			},
		},
		{
			// A plain rename replaces an empty folder.
			name: "an empty folder at the removal path just before the rename", write: writeDraftIdentity,
			phase: PromotionCommitted, code: PromotionRecoveryRemovalConflict,
			interfere: func(f *promotionCrashFixture) (func() error, error) {
				removal := promotedDraftRemovalPath(f.source)
				return func() error { return os.Remove(removal) }, os.Mkdir(removal, 0o700)
			},
		},
		{
			name: "the moved draft was replaced", write: writeDraftMoved,
			phase: PromotionCommitted, code: PromotionRecoveryRemovalConflict,
			interfere: func(f *promotionCrashFixture) (func() error, error) {
				return f.replaceWithCopy(promotedDraftRemovalPath(f.source))
			},
		},
		{
			name: "the draft was replaced by an identical copy", write: writeDraftIdentity,
			phase: PromotionCommitted, code: PromotionRecoveryRemovalConflict,
			interfere: func(f *promotionCrashFixture) (func() error, error) {
				return f.replaceWithCopy(f.source)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			resolve := func() error { return nil }
			_, err := NewPromotionEngine(&promotionWrites{Registry: reg, around: at(tc.write, true, func() error {
				undo, err := tc.interfere(f)
				if err == nil {
					resolve = undo
				}
				return err
			})}, nil).Run(t.Context(), f.projectID)
			t.Cleanup(func() { _ = resolve() })
			requireStopped := func(err error) {
				t.Helper()
				var stepErr *PromotionStepError
				if !errors.As(err, &stepErr) || stepErr.Phase != tc.phase || stepErr.Code != tc.code {
					t.Fatalf("run error = %v (%#v) want %s/%s", err, stepErr, tc.phase, tc.code)
				}
				stored, err := f.reopen(t).GetPromotion(t.Context(), f.projectID)
				testutil.FailErr(t, "read stopped promotion", err)
				if stored.Phase != tc.phase || stored.RecoveryCode != tc.code {
					t.Fatalf("stored promotion = %s/%s want %s/%s", stored.Phase, stored.RecoveryCode, tc.phase, tc.code)
				}
			}
			requireStopped(err)

			_, err = ReconcileHostStorage(filepath.Dir(filepath.Dir(f.source)), map[string]struct{}{f.projectID: {}})
			testutil.FailErr(t, "sweep host storage", err)
			_, err = f.recover(t)
			requireStopped(err)
			testutil.FailErr(t, "resolve the reason", resolve())
			f.restart(t)
		})
	}
}

// A draft that was moved but not yet confirmed is checked again. A changed one
// goes back to its place, or stays where it is while something else is there.
func TestChangedDraftFoundMovedAtRestartIsKept(t *testing.T) {
	for _, tc := range []struct {
		name     string
		occupant []string
	}{
		{name: "old place free"},
		{name: "empty folder at the old place", occupant: []string{""}},
		{name: "files at the old place", occupant: []string{"", "theirs.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, reg := newPromotionCrashFixture(t)
			_, err := NewPromotionEngine(&promotionWrites{Registry: reg, around: at(writeDraftMoved, false, crash)}, nil).Run(t.Context(), f.projectID)
			if !errors.Is(err, errPromotionCrash) {
				t.Fatalf("run error = %v want crash", err)
			}
			moved := promotedDraftRemovalPath(f.source)
			testutil.FailErr(t, "save into the moved draft", os.WriteFile(filepath.Join(moved, "later.txt"), []byte("later"), 0o600))
			for i, name := range tc.occupant {
				path := filepath.Join(f.source, name)
				if i == 0 {
					err = os.Mkdir(path, 0o700)
				} else {
					err = os.WriteFile(path, []byte("theirs"), 0o600)
				}
				testutil.FailErr(t, "occupy the old place", err)
			}
			requireKept := func(later, reported string) {
				t.Helper()
				if _, err := f.recover(t); !errors.Is(err, ErrPromotionDraftChanged) {
					t.Fatalf("recovery error = %v want %v", err, ErrPromotionDraftChanged)
				}
				if got, err := os.ReadFile(filepath.Join(later, "later.txt")); err != nil || string(got) != "later" {
					t.Fatalf("saved file = %q err=%v", got, err)
				}
				p, err := f.reopen(t).Get(t.Context(), f.projectID)
				testutil.FailErr(t, "read project", err)
				if !SamePath(p.LeftoverDraft, reported) {
					t.Fatalf("leftover draft = %q want %q", p.LeftoverDraft, reported)
				}
			}
			switch len(tc.occupant) {
			case 1:
				requireKept(moved, moved)
			case 2:
				requireKept(moved, f.source)
				if got, err := os.ReadFile(filepath.Join(f.source, "theirs.txt")); err != nil || string(got) != "theirs" {
					t.Fatalf("their file = %q err=%v", got, err)
				}
			}
			testutil.FailErr(t, "free the old place", os.RemoveAll(f.source))
			requireKept(f.source, f.source)
			testutil.FailErr(t, "take the saved file away", os.Remove(filepath.Join(f.source, "later.txt")))
			f.restart(t)
		})
	}
}

// replaceWithCopy puts an identical copy in place of the folder at path. The
// original stays alive, so the copy cannot reuse its identity.
func (f *promotionCrashFixture) replaceWithCopy(path string) (func() error, error) {
	aside := filepath.Join(filepath.Dir(filepath.Dir(f.source)), "aside")
	original := filepath.Join(aside, "original")
	if err := errors.Join(os.Mkdir(aside, 0o700), os.Rename(path, original)); err != nil {
		return nil, err
	}
	return func() error {
		return errors.Join(os.Rename(path, filepath.Join(aside, "copy")), os.Rename(original, path))
	}, workspace.CopyTreeExact(context.Background(), original, path)
}

func pathWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(fspath.CanonicalPath(root), fspath.CanonicalPath(target))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func TestPromotionRemovalPathOutsideAgentConfinement(t *testing.T) {
	admissiontest.Enable(t)
	f, _ := newPromotionCrashFixture(t)
	dataDir := filepath.Dir(filepath.Dir(f.source))
	t.Setenv(configdir.EnvConfigDir, dataDir)
	removal := promotedDraftRemovalPath(f.source)
	siblingDraft := filepath.Join(filepath.Dir(f.source), "other-draft")
	testutil.FailErr(t, "create sibling draft", os.MkdirAll(siblingDraft, 0o700))
	testutil.FailErr(t, "create promoted destination", os.MkdirAll(f.destination, 0o700))
	scratch := enginepaths.SessionScratchUnder(dataDir, "session-1")
	testutil.FailErr(t, "create session scratch", os.MkdirAll(scratch, 0o700))
	action, err := confine.NewActionWorkspace()
	testutil.FailErr(t, "create action workspace", err)
	t.Cleanup(func() { _ = os.RemoveAll(action.Path()) })

	for _, tc := range []struct {
		name string
		root string
	}{
		{name: "draft root", root: f.source},
		{name: "promoted destination", root: f.destination},
		{name: "sibling draft root", root: siblingDraft},
	} {
		c, applied := confine.DefaultConfinement(confine.Request{
			ProjectID:          f.projectID,
			Roots:              []string{tc.root},
			SessionScratchRoot: scratch,
			ActionWorkspace:    action,
		})
		if !applied || c == nil {
			t.Fatalf("default confinement was not applied for %s", tc.name)
		}
		granted := append(slices.Clone(c.GrantedWriteRoots), c.Workspaces.Action.Path())
		writeRoots, err := confine.WriteRootsForBoundary(c.Roots, granted, c.Workspaces.SessionScratch)
		testutil.FailErr(t, "compute write roots for "+tc.name, err)
		for _, root := range writeRoots {
			if pathWithinRoot(root, removal) {
				t.Fatalf("removal path %s is reachable under %s write root %s", removal, tc.name, root)
			}
		}
	}
	if !confine.ControlPlaneWriteDenied(fspath.CanonicalPath(dataDir)) {
		t.Fatalf("control-plane data dir %s is not denied by control-plane write floor", dataDir)
	}
	if denied, ok := confine.DefaultConfinement(confine.Request{
		ProjectID:         f.projectID,
		Roots:             []string{f.source},
		GrantedWriteRoots: []string{dataDir},
	}); ok || denied != nil {
		t.Fatalf("confinement admitted write grant %s reaching control-plane data dir", dataDir)
	}
}

// An empty folder in the draft's place holds nothing to keep, so it never stops
// a save, whoever put it there.
func TestPromotionFinishesOverAnEmptyFolderAtTheOldDraftPlace(t *testing.T) {
	for _, finder := range []bool{false, true} {
		for _, emptied := range []bool{false, true} {
			t.Run(fmt.Sprintf("finder=%t/emptied=%t", finder, emptied), func(t *testing.T) {
				f, reg := newPromotionCrashFixture(t)
				_, err := NewPromotionEngine(&promotionWrites{Registry: reg, around: at(writeDraftIdentity, true, crash)}, nil).Run(t.Context(), f.projectID)
				if !errors.Is(err, errPromotionCrash) {
					t.Fatalf("run error = %v want crash", err)
				}
				if emptied {
					entries, err := os.ReadDir(f.source)
					testutil.FailErr(t, "list the draft", err)
					for _, entry := range entries {
						testutil.FailErr(t, "empty the draft", os.RemoveAll(filepath.Join(f.source, entry.Name())))
					}
				} else {
					testutil.FailErr(t, "take the draft away", os.Rename(f.source, filepath.Join(t.TempDir(), "theirs")))
					testutil.FailErr(t, "create an empty folder", os.Mkdir(f.source, 0o700))
				}
				if finder {
					testutil.FailErr(t, "open it in Finder", os.WriteFile(filepath.Join(f.source, ".DS_Store"), []byte("view"), 0o600))
				}
				f.restart(t)
			})
		}
	}
}
