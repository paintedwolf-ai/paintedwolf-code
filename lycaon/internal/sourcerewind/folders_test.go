package sourcerewind_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourcerewind"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type plannedRewind sourceledger.RewindPlan

func (p plannedRewind) PlanRewind(context.Context, string, string, []string) (sourceledger.RewindPlan, error) {
	return sourceledger.RewindPlan(p), nil
}

// folderSwap is a rewind that puts an entry where a folder stands, or the
// folder where the entry stands.
type folderSwap struct {
	name     string
	entry    stepSide
	toFolder bool
}

func folderSwaps() []folderSwap {
	file := stepSide{"place", api.SourceVersionStateContent, "typed"}
	link := stepSide{"place", api.SourceVersionStateLink, "elsewhere"}
	return []folderSwap{
		{"file comes back", file, false}, {"link comes back", link, false},
		{"folder comes back over a file", file, true}, {"folder comes back over a link", link, true},
	}
}

// newFolderFixture has the folder's files and the entry in history, one side on
// disk, and the other as the rewind's target. elsewhere holds the same names, so
// a link at the place leads to files that are not part of the rewind.
func newFolderFixture(t *testing.T, handle db.Handle, swap folderSwap) *recoveryFixture {
	t.Helper()
	rootDir := t.TempDir()
	projectID, rootID := "proj-"+uuid.NewString(), "root-"+uuid.NewString()
	seedProjectRoot(t, handle, projectID, rootID, rootDir)
	ledger := sourceledger.New(handle, filepath.Join(t.TempDir(), "source-content"), sourceledger.Timing{})
	proj := &project.Project{ID: projectID, SourceBranch: sourcebranch.Trunk,
		Roots: []project.Root{{ID: rootID, ProjectID: projectID, Path: rootDir, IsPrimary: true}}}
	f := &recoveryFixture{handle: handle, ledger: ledger, mutations: projectsource.NewSourceMutationService(handle, ledger), proj: proj, rootDir: rootDir}

	testutil.FailErr(t, "make other folder", os.MkdirAll(filepath.Join(rootDir, "elsewhere", "deep"), 0o755))
	testutil.FailErr(t, "write other file", os.WriteFile(filepath.Join(rootDir, "elsewhere", "deep", "b.txt"), []byte("other"), 0o644))
	inFolder := []stepSide{{"place/a.txt", api.SourceVersionStateContent, "ay"}, {"place/deep/b.txt", api.SourceVersionStateContent, "bee"}}
	onDisk, toCome := inFolder, []stepSide{swap.entry}
	if swap.toFolder {
		onDisk, toCome = toCome, onDisk
	} else {
		testutil.FailErr(t, "make folder", os.MkdirAll(filepath.Join(rootDir, "place", "deep"), 0o755))
		testutil.FailErr(t, "set inner mode", os.Chmod(filepath.Join(rootDir, "place", "deep"), 0o711))
		testutil.FailErr(t, "set outer mode", os.Chmod(filepath.Join(rootDir, "place"), 0o750))
	}
	var plan plannedRewind
	add := func(side stepSide, present bool) {
		version := side.version(rootID)
		absent := stepSide{side.path, api.SourceVersionStateAbsent, ""}.version(rootID)
		kind := sourceledger.EntryKindFile
		if side.state == api.SourceVersionStateLink {
			kind = sourceledger.EntryKindLink
		}
		record := sourceledger.RecordInput{RecordLocation: sourceledger.RecordLocation{RootID: rootID, Path: side.path, EntryKind: kind},
			ProjectID: projectID, BranchID: sourcebranch.Trunk, Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginUser,
			OperationID: uuid.NewString(), After: version.Content, AfterSHA256: version.SHA256}
		testutil.FailErr(t, "record "+side.path, ledger.Record(t.Context(), record))
		file := sourceledger.RewindFile{BranchID: sourcebranch.Trunk, Expected: version, Target: absent}
		testutil.FailErr(t, "read file", handle.QueryRowContext(t.Context(),
			`SELECT file_id FROM source_effects WHERE project_id = ? AND path = ?`, projectID, side.path).Scan(&file.FileID))
		switch {
		case !present:
			record.Op, record.OperationID, record.FileID = api.SourceChangeOpDelete, uuid.NewString(), file.FileID
			record.Before, record.BeforeSHA256, record.After, record.AfterSHA256 = version.Content, version.SHA256, nil, ""
			testutil.FailErr(t, "record removal of "+side.path, ledger.Record(t.Context(), record))
			file.Expected, file.Target = absent, version
		case side.state == api.SourceVersionStateLink:
			testutil.FailErr(t, "place link", os.Symlink(side.body, filepath.Join(rootDir, side.path)))
		default:
			testutil.FailErr(t, "write "+side.path, os.WriteFile(filepath.Join(rootDir, side.path), []byte(side.body), 0o644))
		}
		plan.Files = append(plan.Files, file)
	}
	// The entry to come is first, so only the service's own order is right.
	for _, side := range toCome {
		add(side, false)
	}
	for _, side := range onDisk {
		add(side, true)
	}
	f.service = &sourcerewind.Service{Planner: plan, Mutations: f.mutations}
	return f
}

func (f *recoveryFixture) prepare(t *testing.T) {
	t.Helper()
	var err error
	f.op, err = f.service.Prepare(t.Context(), f.proj, "", nil)
	testutil.FailErr(t, "prepare rewind", err)
}

// tree maps every entry to its mode and content, without entries that a stopped
// removal left aside.
func (f *recoveryFixture) tree(t *testing.T) map[string]string {
	t.Helper()
	found := map[string]string{}
	testutil.FailErr(t, "read folder", filepath.WalkDir(f.rootDir, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == f.rootDir || strings.HasPrefix(entry.Name(), fseffect.RemovalNamePrefix) {
			return err
		}
		rel, err := filepath.Rel(f.rootDir, name)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		var body string
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			body, err = os.Readlink(name)
		case info.Mode().IsRegular():
			var raw []byte
			raw, err = os.ReadFile(name)
			body = string(raw)
		}
		found[filepath.ToSlash(rel)] = info.Mode().String() + " " + body
		return err
	}))
	return found
}

func TestFileAndFolderChangePlacesAfterEveryStop(t *testing.T) {
	for _, swap := range folderSwaps() {
		for _, goesOn := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/goes on %v", swap.name, goesOn), func(t *testing.T) {
				handle := testdbfixture.Open(t, "rewind-folders.db")
				apply := func(f *recoveryFixture) rewindCall {
					return func(s *sourcerewind.Service, op *sourcerewind.Operation, save func() error) error {
						return s.Apply(t.Context(), f.proj, op, save)
					}
				}
				back := func(s *sourcerewind.Service, op *sourcerewind.Operation, save func() error) error {
					return s.Rollback(t.Context(), op, save)
				}
				whole := newFolderFixture(t, handle, swap)
				whole.prepare(t)
				before := whole.tree(t)
				_, err := whole.runUntil(t, 0, apply(whole))
				testutil.FailErr(t, "apply", err)
				testutil.FailErr(t, "verify", whole.op.Verify())
				after := whole.tree(t)
				for _, file := range whole.op.Files {
					mode, there := after[file.Target.Path]
					there = there && !strings.HasPrefix(mode, "d")
					if there != (file.Target.State != api.SourceVersionStateAbsent) {
						t.Fatalf("after the rewind = %v, want %s %s", after, file.Target.Path, file.Target.State)
					}
				}
				for stop, stopped := 1, true; stopped; stop++ {
					f := newFolderFixture(t, handle, swap)
					f.prepare(t)
					stopped, err = f.runUntil(t, stop, apply(f))
					testutil.FailErr(t, fmt.Sprintf("run to write %d", stop), err)
					want, phase, call := after, sourcerewind.PhaseFilesApplied, apply(f)
					if !goesOn {
						want, phase, call = before, sourcerewind.PhaseRolledBack, back
					}
					// Stop the recovery as well before it may finish.
					again := stop%5 + 1
					_, err = f.runUntil(t, again, call)
					testutil.FailErr(t, fmt.Sprintf("recover from write %d to write %d", stop, again), err)
					_, err = f.runUntil(t, 0, call)
					testutil.FailErr(t, fmt.Sprintf("recover from writes %d and %d", stop, again), err)
					if got := f.tree(t); !maps.Equal(got, want) || f.op.Phase != phase {
						t.Fatalf("after stops at %d and %d: %s %v, want %s %v", stop, again, f.op.Phase, got, phase, want)
					}
				}
			})
		}
	}
}

// An entry of someone else in the folder is named before the rewind and kept
// when it appears later.
func TestFolderWithAnotherEntryStaysWhole(t *testing.T) {
	for _, other := range []string{"place/own.txt", "place/deep/own.txt", "place/own"} {
		for when, step := range map[string]int{"before the plan": 0, "after the plan": 1, "during the first step": 2, "during the second step": 3} {
			t.Run(other+"/"+when, func(t *testing.T) {
				f := newFolderFixture(t, testdbfixture.Open(t, "rewind-others.db"), folderSwaps()[0])
				addOther := func() {
					name := filepath.Join(f.rootDir, other)
					if filepath.Ext(other) == "" {
						testutil.FailErr(t, "add folder", os.Mkdir(name, 0o755))
						return
					}
					testutil.FailErr(t, "add file", os.WriteFile(name, []byte("own"), 0o600))
				}
				if step == 0 {
					addOther()
					want := f.tree(t)
					_, err := f.service.Prepare(t.Context(), f.proj, "", nil)
					var blocked *sourceledger.RewindBlockedError
					if !errors.As(err, &blocked) || len(blocked.Issues) != 1 || blocked.Issues[0].Path != other || blocked.Issues[0].Code != "destination_occupied" {
						t.Fatalf("plan = %v, want %s in the way", err, other)
					}
					if got := f.tree(t); !maps.Equal(got, want) {
						t.Fatalf("folder = %v, want %v", got, want)
					}
					return
				}
				f.prepare(t)
				if step == 1 {
					addOther()
				}
				steps := 1
				f.service.Mutations = &prepareHookJournal{Journal: f.mutations, onPrepare: func(sourceeffect.Plan) {
					steps++
					if steps == step {
						addOther()
					}
				}}
				want := f.tree(t)
				if err := f.service.Apply(t.Context(), f.proj, f.op, func() error { return nil }); err == nil {
					t.Fatal("rewind took a folder with another entry")
				}
				got := f.tree(t)
				if _, kept := got[other]; !kept {
					t.Fatalf("%s is gone: %v", other, got)
				}
				if step > 1 {
					delete(got, other)
				}
				if !maps.Equal(got, want) || f.op.Phase != sourcerewind.PhaseRolledBack {
					t.Fatalf("%s %v, want everything back: %v", f.op.Phase, got, want)
				}
			})
		}
	}
}
