package sourcerewind_test

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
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
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

type stepSide struct {
	path  string
	state api.SourceVersionState
	body  string
}

type stepKind struct {
	name          string
	before, after stepSide
}

func stepKinds() []stepKind {
	const file, link, absent = api.SourceVersionStateContent, api.SourceVersionStateLink, api.SourceVersionStateAbsent
	return []stepKind{
		{"plain rename", stepSide{"old.txt", file, "body"}, stepSide{"new.txt", file, "body"}},
		{"plain rename with new content", stepSide{"old.txt", file, "body"}, stepSide{"new.txt", file, "changed"}},
		{"case-only rename", stepSide{"readme.md", file, "body"}, stepSide{"README.md", file, "body"}},
		{"case-only rename with new content", stepSide{"readme.md", file, "body"}, stepSide{"README.md", file, "changed"}},
		{"link", stepSide{"link", link, "one"}, stepSide{"link", link, "two"}},
		{"link replaced by a file", stepSide{"entry", link, "one"}, stepSide{"entry", file, "body"}},
		{"file replaced by a link", stepSide{"entry", file, "body"}, stepSide{"entry", link, "one"}},
		{"link rename", stepSide{"old", link, "one"}, stepSide{"new", link, "one"}},
		{"case-only link rename", stepSide{"link", link, "one"}, stepSide{"LINK", link, "one"}},
		{"deletion", stepSide{"file.txt", file, "body"}, stepSide{"file.txt", absent, ""}},
		{"link deletion", stepSide{"link", link, "one"}, stepSide{"link", absent, ""}},
	}
}

func (s stepSide) version(rootID string) sourceledger.RestorableVersion {
	v := sourceledger.RestorableVersion{RootID: rootID, Path: s.path, State: s.state}
	if s.state != api.SourceVersionStateAbsent {
		v.Content, v.SHA256 = []byte(s.body), textfile.SHA256([]byte(s.body))
	}
	return v
}

// files is the folder listing when this side is on disk.
func (s stepSide) files() map[string]string {
	switch s.state {
	case api.SourceVersionStateAbsent:
		return map[string]string{}
	case api.SourceVersionStateLink:
		return map[string]string{s.path: "-> " + s.body}
	default:
		return map[string]string{s.path: s.body}
	}
}

func newStepFixture(t *testing.T, handle db.Handle, kind stepKind) *recoveryFixture {
	t.Helper()
	rootDir := t.TempDir()
	projectID, rootID := "proj-"+uuid.NewString(), "root-"+uuid.NewString()
	seedProjectRoot(t, handle, projectID, rootID, rootDir)
	ledger := sourceledger.New(handle, filepath.Join(t.TempDir(), "source-content"), sourceledger.Timing{})
	mutations := projectsource.NewSourceMutationService(handle, ledger)
	proj := &project.Project{ID: projectID, SourceBranch: sourcebranch.Trunk,
		Roots: []project.Root{{ID: rootID, ProjectID: projectID, Path: rootDir, IsPrimary: true}}}

	abs := filepath.Join(rootDir, kind.before.path)
	entryKind := sourceledger.EntryKindFile
	if kind.before.state == api.SourceVersionStateLink {
		entryKind = sourceledger.EntryKindLink
		testutil.FailErr(t, "seed link", os.Symlink(kind.before.body, abs))
	} else {
		testutil.FailErr(t, "seed file", os.WriteFile(abs, []byte(kind.before.body), 0o644))
	}
	before, after := kind.before.version(rootID), kind.after.version(rootID)
	testutil.FailErr(t, "seed history", ledger.Record(t.Context(), sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: rootID, Path: before.Path, EntryKind: entryKind},
		ProjectID:      projectID, BranchID: sourcebranch.Trunk, Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginUser,
		OperationID: uuid.NewString(), After: before.Content, AfterSHA256: before.SHA256,
	}))
	var fileID string
	testutil.FailErr(t, "read seeded file", handle.QueryRowContext(t.Context(),
		`SELECT file_id FROM source_effects WHERE project_id = ? LIMIT 1`, projectID).Scan(&fileID))
	return &recoveryFixture{handle: handle, ledger: ledger, mutations: mutations, proj: proj, rootDir: rootDir,
		service: &sourcerewind.Service{Planner: ledger.Comparisons, Mutations: mutations},
		op: &sourcerewind.Operation{AttemptID: uuid.NewString(), ProjectID: projectID, WorkspaceID: proj.WorkspaceID(), Phase: sourcerewind.PhasePrepared,
			Files: []sourcerewind.File{{
				RewindFile: sourceledger.RewindFile{FileID: fileID, BranchID: sourcebranch.Trunk, Expected: before, Target: after},
				RootPath:   rootDir, AllowedRoots: []string{rootDir}, Mode: 0o644,
			}}}}
}

// folder lists exact names. A stop inside a removal also leaves the entry under
// a removal name, which held reports apart.
func (f *recoveryFixture) folder(t *testing.T) (files map[string]string, held []string) {
	t.Helper()
	entries, err := os.ReadDir(f.rootDir)
	testutil.FailErr(t, "list folder", err)
	files = map[string]string{}
	for _, entry := range entries {
		path := filepath.Join(f.rootDir, entry.Name())
		var body string
		if entry.Type()&os.ModeSymlink != 0 {
			body, err = os.Readlink(path)
			body = "-> " + body
		} else {
			var raw []byte
			raw, err = os.ReadFile(path)
			body = string(raw)
		}
		testutil.FailErr(t, "read "+entry.Name(), err)
		if strings.HasPrefix(entry.Name(), ".paintedwolf-remove-") {
			held = append(held, body)
			continue
		}
		files[entry.Name()] = body
	}
	return files, held
}

// processStop ends the running goroutine after a chosen write to disk or
// journal, so no later code of the app runs, as when the process is killed.
type processStop struct {
	sourceeffect.Journal
	writes, stopAfter int
}

func (s *processStop) wrote() {
	s.writes++
	if s.writes == s.stopAfter {
		runtime.Goexit()
	}
}

func (s *processStop) PrepareEffect(ctx context.Context, plan sourceeffect.Plan) (sourceeffect.Pending, error) {
	pending, err := s.Journal.PrepareEffect(ctx, plan)
	if err != nil {
		return nil, err
	}
	s.wrote()
	return &stoppingPending{Pending: pending, stop: s}, nil
}

type stoppingPending struct {
	sourceeffect.Pending
	stop *processStop
}

func (p *stoppingPending) Finish(ctx context.Context, state *fseffect.PublicationState, effectErr error) error {
	p.stop.wrote()
	err := p.Pending.Finish(ctx, state, effectErr)
	p.stop.wrote()
	return err
}

type rewindCall func(*sourcerewind.Service, *sourcerewind.Operation, func() error) error

// runUntil restarts the app, runs call and stops after the given write. Zero
// never stops. The returned operation is what a later start reads from disk.
func (f *recoveryFixture) runUntil(t *testing.T, stopAfter int, call rewindCall) (stopped bool, err error) {
	t.Helper()
	service := f.restart(t)
	stop := &processStop{Journal: service.Mutations, stopAfter: stopAfter}
	service.Mutations = stop
	defer sourcerewind.SetTestHookBetweenWrites(stop.wrote)()
	defer sourcerewind.SetTestHookBeforeRemoveCommit(func() error { stop.wrote(); return nil })()
	op := unmarshalOp(t, marshalOp(t, f.op))
	saved := marshalOp(t, op)
	done := make(chan struct{})
	stopped = true
	go func() {
		defer close(done)
		err = call(service, op, func() error {
			saved = marshalOp(t, op)
			stop.wrote()
			return nil
		})
		stopped = false
	}()
	<-done
	f.op = unmarshalOp(t, saved)
	return stopped, err
}

func (f *recoveryFixture) requireSettled(t *testing.T, kind stepKind, applied bool) {
	t.Helper()
	want, phase := kind.before.files(), sourcerewind.PhaseRolledBack
	if applied {
		want, phase = kind.after.files(), sourcerewind.PhaseFilesApplied
		testutil.FailErr(t, "verify applied rewind", f.op.Verify())
	}
	if got, _ := f.folder(t); !maps.Equal(got, want) {
		t.Fatalf("folder = %v, want %v", got, want)
	}
	if f.op.Phase != phase || f.op.Pending {
		t.Fatalf("operation = %s pending=%v, want %s", f.op.Phase, f.op.Pending, phase)
	}
	forward := f.countHistory(t, kind.after.path, sourceledger.CauseSessionRewind)
	back := f.countHistory(t, kind.before.path, sourceledger.CauseSessionRewindRollback)
	if applied && (forward != 1 || back != 0) || !applied && (forward > 1 || forward != back) {
		t.Fatalf("history has %d steps forwards and %d back, applied=%v", forward, back, applied)
	}
	side := kind.before
	if applied {
		side = kind.after
	}
	var state string
	testutil.FailErr(t, "read recorded state", f.handle.QueryRowContext(t.Context(),
		`SELECT state FROM source_branch_heads WHERE project_id = ? AND path = ?`, f.proj.ID, side.path).Scan(&state))
	if state != string(side.state) {
		t.Fatalf("history records %s as %s, want %s", side.path, state, side.state)
	}
}

func (f *recoveryFixture) requireSomeCopy(t *testing.T, kind stepKind) {
	t.Helper()
	if kind.after.state == api.SourceVersionStateAbsent {
		return
	}
	files, held := f.folder(t)
	old, changed := kind.before.files()[kind.before.path], kind.after.files()[kind.after.path]
	for _, path := range []string{kind.before.path, kind.after.path} {
		if body, ok := files[path]; ok && (body == old || body == changed) {
			return
		}
	}
	t.Fatalf("no copy left under either name: %v, held %v", files, held)
}

func TestStepSurvivesAStopAfterEveryWrite(t *testing.T) {
	apply := func(f *recoveryFixture) rewindCall {
		return func(s *sourcerewind.Service, op *sourcerewind.Operation, save func() error) error {
			return s.Apply(t.Context(), f.proj, op, save)
		}
	}
	back := func(s *sourcerewind.Service, op *sourcerewind.Operation, save func() error) error {
		return s.Rollback(t.Context(), op, save)
	}
	for _, kind := range stepKinds() {
		for _, route := range []struct {
			name             string
			startsApplied    bool
			first, afterStop func(*recoveryFixture) rewindCall
			endsApplied      bool
		}{
			{"forwards, continue", false, apply, apply, true},
			{"forwards, take back", false, apply, func(*recoveryFixture) rewindCall { return back }, false},
			{"backwards, continue", true, func(*recoveryFixture) rewindCall { return back }, func(*recoveryFixture) rewindCall { return back }, false},
		} {
			t.Run(kind.name+"/"+route.name, func(t *testing.T) {
				handle := testdbfixture.Open(t, "rewind-stops.db")
				// Stop once and recover. A step left half done is also stopped after
				// every write of that recovery before it may finish.
				for first, stoppedFirst := 1, true; stoppedFirst; first++ {
					for second, stoppedSecond := 1, true; stoppedSecond; second++ {
						f := newStepFixture(t, handle, kind)
						if route.startsApplied {
							_, err := f.runUntil(t, 0, apply(f))
							testutil.FailErr(t, "apply before going back", err)
						}
						var err error
						stoppedFirst, err = f.runUntil(t, first, route.first(f))
						testutil.FailErr(t, fmt.Sprintf("run to write %d", first), err)
						f.requireSomeCopy(t, kind)
						if !stoppedFirst {
							f.requireSettled(t, kind, !route.startsApplied)
							break
						}
						files, _ := f.folder(t)
						if maps.Equal(files, kind.before.files()) || maps.Equal(files, kind.after.files()) {
							second = 0
						}
						stoppedSecond, err = f.runUntil(t, second, route.afterStop(f))
						testutil.FailErr(t, fmt.Sprintf("recover from write %d to write %d", first, second), err)
						f.requireSomeCopy(t, kind)
						if stoppedSecond {
							_, err = f.runUntil(t, 0, route.afterStop(f))
							testutil.FailErr(t, fmt.Sprintf("recover from writes %d and %d", first, second), err)
						}
						f.requireSettled(t, kind, route.endsApplied)
					}
				}
			})
		}
	}
}

// A change by someone else between the plan and the step is neither claimed nor
// undone, whether the app keeps running or stops right after noting the step.
func TestStepLeavesAChangeBySomeoneElse(t *testing.T) {
	const theirs = "someone else"
	for _, kind := range stepKinds() {
		for _, change := range []struct {
			name string
			// adopted marks a disk that a stopped app cannot tell from its own.
			adopted bool
			make    func(before, after string) error
		}{
			{"writes the old name", false, func(before, _ string) error {
				if err := os.Remove(before); err != nil {
					return err
				}
				return os.WriteFile(before, []byte(theirs), 0o644)
			}},
			{"renames it", true, os.Rename},
			{"adds a hard link", false, os.Link},
		} {
			if change.name != "writes the old name" && kind.before.path == kind.after.path ||
				change.name == "adds a hard link" && kind.before.state != api.SourceVersionStateContent {
				continue
			}
			for _, afterwards := range []string{"keeps running", "stops and continues", "stops and takes back"} {
				t.Run(kind.name+"/"+change.name+"/"+afterwards, func(t *testing.T) {
					f := newStepFixture(t, testdbfixture.Open(t, "rewind-others.db"), kind)
					before, after := filepath.Join(f.rootDir, kind.before.path), filepath.Join(f.rootDir, kind.after.path)
					if _, err := os.Lstat(after); change.name == "adds a hard link" && err == nil {
						t.Skip("this disk cannot hold both spellings")
					}
					applyWith := func(noted func()) rewindCall {
						return func(s *sourcerewind.Service, op *sourcerewind.Operation, save func() error) error {
							s.Mutations = &prepareHookJournal{Journal: s.Mutations, onPrepare: func(sourceeffect.Plan) { noted() }}
							return s.Apply(t.Context(), f.proj, op, save)
						}
					}
					var changed map[string]string
					interfere := func() {
						if changed == nil {
							testutil.FailErr(t, change.name, change.make(before, after))
							changed, _ = f.folder(t)
						}
					}
					var err error
					if afterwards == "keeps running" {
						_, err = f.runUntil(t, 0, applyWith(interfere))
					} else {
						// Writes: applying, pending, then the prepared row.
						stopped, stopErr := f.runUntil(t, 3, applyWith(func() {}))
						if !stopped {
							t.Fatalf("app was not stopped after noting the step: %v", stopErr)
						}
						interfere()
						if afterwards == "stops and continues" {
							_, err = f.runUntil(t, 0, applyWith(func() {}))
						} else {
							_, err = f.runUntil(t, 0, func(s *sourcerewind.Service, op *sourcerewind.Operation, save func() error) error {
								return s.Rollback(t.Context(), op, save)
							})
						}
					}
					got, held := f.folder(t)
					if afterwards != "keeps running" && change.adopted {
						f.requireSomeCopy(t, kind)
						return
					}
					if err == nil || !maps.Equal(got, changed) || len(held) != 0 {
						t.Fatalf("err = %v, folder = %v held %v, want an error and %v", err, got, held, changed)
					}
					if n := f.countHistory(t, kind.after.path, sourceledger.CauseSessionRewind); n != 0 {
						t.Fatalf("history claims %d steps for a change by someone else", n)
					}
				})
			}
		}
	}
}
