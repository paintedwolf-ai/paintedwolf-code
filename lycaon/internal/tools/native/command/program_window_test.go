package command_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

const writeGen = `external -- /bin/sh -c 'echo generated > gen.txt'`

// windowFixture is a program entry whose root has a real source ledger, with
// every window open counted.
type windowFixture struct {
	*programtest.Fixture
	ledger             *sourceledger.Store
	opener             *countingOpener
	clock              programtest.HeldClock
	continuousCoverage atomic.Bool
}

// countingOpener counts opens around the real ledger. before, when set, runs
// inside the open, as a reconcile pass would.
type countingOpener struct {
	inner  sourceledger.CommandWindowOpener
	opens  atomic.Int32
	before func(context.Context) error
	last   atomic.Pointer[sourceledger.OpenCommandWindow]
}

func (o *countingOpener) OpenCommandWindow(ctx context.Context, in sourceledger.CommandWindowInput) (*sourceledger.OpenCommandWindow, error) {
	o.opens.Add(1)
	if o.before != nil {
		if err := o.before(ctx); err != nil {
			return nil, err
		}
	}
	win, err := o.inner.OpenCommandWindow(ctx, in)
	if win != nil {
		o.last.Store(win)
	}
	return win, err
}

func (o *countingOpener) PlaceScratch(ctx context.Context, projectID, sessionID, dir string) error {
	return o.inner.PlaceScratch(ctx, projectID, sessionID, dir)
}

func newWindowFixture(t *testing.T, timing sourceledger.Timing) *windowFixture {
	t.Helper()
	repochangetest.Acquire(t)
	f := programtest.New(t, programtest.Options{})
	ledger := f.AttachLedger(t, timing)
	opener := &countingOpener{inner: ledger.Commands}
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		tc.Source.Commands = opener
	}
	clock := programtest.NewHeldClock()
	f.Runtime.Clock, f.Runtime.ParkThreshold = clock, time.Hour
	fixture := &windowFixture{Fixture: f, ledger: ledger, opener: opener, clock: clock}
	// Retire each observed stream to exercise settlement without coverage.
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, event repochange.Event) {
		if event.ProjectDir == f.Dir && slices.Contains(event.Sources(), repochange.SourceWatcher) && !fixture.continuousCoverage.Load() {
			repochange.CloseRoot(f.Dir)
		}
	}))
	return fixture
}

func (f *windowFixture) run(t *testing.T, source string) command.ProgramOutcome {
	t.Helper()
	outcome, continued := f.RunToCompletion(t, source)
	if win := f.opener.last.Load(); continued && win != nil && outcome.SourceWindow == nil {
		outcome.SourceWindow = &hostcmd.SourceWindow{ID: win.ID, Settled: win.IsSettled()}
	}
	return outcome
}

// effects reads the session's recorded effects by path.
func (f *windowFixture) effects(t *testing.T) map[string]sourceledger.Effect {
	t.Helper()
	walk, err := f.ledger.Walk.QueryWalk(t.Context(), testdbseed.DefaultProjectID, sourceledger.Baseline{Kind: sourceledger.BaselineSession, SessionID: f.Session}, 200, 0, sourceledger.CommitLens{})
	testutil.FailErr(t, "query session walk", err)
	effects := map[string]sourceledger.Effect{}
	for _, file := range walk.Files {
		for _, effect := range file.Effects {
			effects[effect.Path] = effect
		}
	}
	return effects
}

func (f *windowFixture) wantWindowEffect(t *testing.T, path, windowID string) {
	t.Helper()
	effect, ok := f.effects(t)[path]
	if !ok {
		t.Fatalf("no session effect for %s: %+v", path, f.effects(t))
	}
	if effect.CommandWindowID != windowID || effect.SessionID != f.Session || effect.Cause != sourceledger.CauseCommandWindow || effect.Origin != api.SourceChangeOriginExternal {
		t.Fatalf("%s effect = %+v, want window %s", path, effect, windowID)
	}
}

func (f *windowFixture) forcePass(t *testing.T, paths ...string) {
	t.Helper()
	repochange.Notify(t.Context(), repochange.Event{ProjectDir: f.Dir, Kind: repochange.WorktreeChanged, Paths: paths, Source: repochange.SourceWatcher})
	var generation int
	testutil.FailErr(t, "read roots generation", f.Database.QueryRowContext(t.Context(), `SELECT roots_generation FROM projects WHERE id = ?`, testdbseed.DefaultProjectID).Scan(&generation))
	testutil.FailErr(t, "force inventory pass", f.ledger.Inventory.EnsureInventory(t.Context(), sourceledger.InventoryRequest{
		ProjectID: testdbseed.DefaultProjectID, RootsGeneration: generation, Roots: []sourceledger.RootSpec{{ID: "r1", Path: f.Dir}}, Force: true,
	}))
}

func TestProgramWindowACCW01UntrustedTokenSettlesBeforeTheResult(t *testing.T) {
	f := newWindowFixture(t, sourceledger.Timing{})
	out := &tools.ToolInvocationOut{}
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		tc.Effects.Out = out
	}
	if outcome := f.run(t, `external -- /bin/sh -c true`); outcome.Status != 0 || out.FilesChanged() {
		t.Fatalf("outcome = %+v, files changed = %t after a program that wrote nothing", outcome, out.FilesChanged())
	}
	outcome := f.run(t, writeGen)
	if outcome.Status != 0 || outcome.SourceWindow == nil || outcome.SourceWindow.ID == "" || !outcome.SourceWindow.Settled {
		t.Fatalf("outcome = %+v, want a settled source window", outcome)
	}
	if !out.FilesChanged() {
		t.Fatal("the program's write does not count as a change of its call")
	}
	f.wantWindowEffect(t, "gen.txt", outcome.SourceWindow.ID)
}

// lateEffects passes on what a program adds to its call after the result.
type lateEffects struct{ arrived chan tools.ProgramEffects }

func (e lateEffects) AppendProgramEffects(_ context.Context, _, _ string, effects tools.ProgramEffects) {
	e.arrived <- effects
}

func TestProgramWindowACCW02TrustedTokenSettlesAfterTheResult(t *testing.T) {
	gate := make(chan time.Time)
	f := newWindowFixture(t, sourceledger.Timing{After: func(time.Duration) <-chan time.Time { return gate }})
	out := &tools.ToolInvocationOut{}
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		tc.Effects.Out = out
	}
	late := lateEffects{arrived: make(chan tools.ProgramEffects, 1)}
	f.Runtime.Effects = late
	f.continuousCoverage.Store(true)
	repochangetest.Watch(t, f.Dir)
	t.Cleanup(func() { repochange.CloseRoot(f.Dir) })
	outcome := f.run(t, writeGen)
	if outcome.SourceWindow == nil || outcome.SourceWindow.Settled {
		t.Fatalf("outcome = %+v, want an unsettled source window", outcome)
	}
	if facts := out.CardFacts; len(facts) != 1 || facts[0].Kind != api.ActionFactSourceObservation ||
		len(facts[0].SourceWindows) != 1 || facts[0].SourceWindows[0] != outcome.SourceWindow.ID {
		t.Fatalf("tool result facts = %+v, want pending window %q", facts, outcome.SourceWindow.ID)
	}
	listed := f.ledger.Commands.OpenSessionWindows(testdbseed.DefaultProjectID, f.Session)
	if len(listed) != 1 || listed[0].ID != outcome.SourceWindow.ID || !listed[0].Closing {
		t.Fatalf("open windows = %+v, want the program's closing window", listed)
	}
	repochange.Notify(t.Context(), repochange.Event{ProjectDir: f.Dir, Kind: repochange.WorktreeChanged, Paths: []string{"gen.txt"}, Source: repochange.SourceWatcher})
	close(gate)
	testutil.AwaitClosed(t, "window settles", listed[0].Settled)
	if effects := testutil.Receive(t, "the settled window's change", late.arrived); !effects.FilesChanged {
		t.Fatalf("late effects = %+v, want a change", effects)
	}
	if listed := f.ledger.Commands.OpenSessionWindows(testdbseed.DefaultProjectID, f.Session); len(listed) != 0 {
		t.Fatalf("settled window still listed: %+v", listed)
	}
	f.wantWindowEffect(t, "gen.txt", outcome.SourceWindow.ID)
}

// A job the program waits on is part of evaluation, however long it runs.
func TestProgramWindowACCW03JobTheProgramWaitsOnIsObserved(t *testing.T) {
	f := newWindowFixture(t, sourceledger.Timing{})
	done := f.StartCall(t, `external -- /bin/sh -c 'echo job > job.txt; until test -e release; do sleep 0.01; done; echo end > after.txt' &
wait`)
	done.AwaitFile(t, filepath.Join(f.Dir, "job.txt"))
	listed := f.ledger.Commands.OpenSessionWindows(testdbseed.DefaultProjectID, f.Session)
	if len(listed) != 1 || listed[0].Closing {
		t.Fatalf("open windows = %+v, want the job's running window", listed)
	}
	testutil.FailErr(t, "release job", os.WriteFile(filepath.Join(f.Dir, "release"), nil, 0o600))
	content, err := done.Result(t)
	testutil.FailErr(t, "run program", err)
	outcome := decodeOutcome(t, content)
	if outcome.SourceWindow == nil || outcome.SourceWindow.ID != listed[0].ID || !outcome.SourceWindow.Settled {
		t.Fatalf("outcome = %+v, want the job's settled window", outcome)
	}
	f.wantWindowEffect(t, "job.txt", outcome.SourceWindow.ID)
	f.wantWindowEffect(t, "after.txt", outcome.SourceWindow.ID)
	if opens := f.opener.opens.Load(); opens != 1 {
		t.Fatalf("window opens = %d, want 1", opens)
	}
}

// A detached job outliving evaluation is observed only until evaluation ends.
func TestProgramWindowACCW03DetachedJobIsObservedUntilEvaluationEnds(t *testing.T) {
	f := newWindowFixture(t, sourceledger.Timing{})
	outcome := f.run(t, `external -- /bin/sh -c 'echo job > job.txt; until test -e release; do sleep 0.01; done; echo end > job.txt; touch finished' &
until [ -e job.txt ]; do sleep 0.01; done`)
	if outcome.SourceWindow == nil || outcome.SourceWindow.ID == "" || !outcome.SourceWindow.Settled {
		t.Fatalf("outcome = %+v, want a window settled with the running job", outcome)
	}
	f.wantWindowEffect(t, "job.txt", outcome.SourceWindow.ID)
	if listed := f.ledger.Commands.OpenSessionWindows(testdbseed.DefaultProjectID, f.Session); len(listed) != 0 {
		t.Fatalf("open windows with only a detached job left = %+v", listed)
	}
	testutil.FailErr(t, "release job", os.WriteFile(filepath.Join(f.Dir, "release"), nil, 0o600))
	testutil.WaitFor(t, "the detached job finishes", func() bool {
		_, err := os.Stat(filepath.Join(f.Dir, "finished"))
		return err == nil
	})
	f.forcePass(t, "job.txt")
	late, ok := f.newestEffect(t, "job.txt")
	if !ok || late.CommandWindowID != "" || late.SessionID != "" || late.Origin != api.SourceChangeOriginExternal {
		t.Fatalf("job's write after evaluation = %+v, want a plain outside change", late)
	}
	if opens := f.opener.opens.Load(); opens != 1 {
		t.Fatalf("window opens = %d, want 1", opens)
	}
}

// One session's dev server costs no other session its attribution, and claims
// nobody's edits.
func TestDetachedJobLeavesOtherSessionsAttributionAndOutsideEditsAlone(t *testing.T) {
	f := newWindowFixture(t, sourceledger.Timing{})
	outcome := f.run(t, `external -- /bin/sh -c 'echo server > server.txt; until test -e release; do sleep 0.01; done; touch finished' &
until [ -e server.txt ]; do sleep 0.01; done`)
	if outcome.SourceWindow == nil || !outcome.SourceWindow.Settled {
		t.Fatalf("outcome = %+v", outcome)
	}
	defer func() {
		testutil.FailErr(t, "release job", os.WriteFile(filepath.Join(f.Dir, "release"), nil, 0o600))
		testutil.WaitFor(t, "the detached job finishes", func() bool {
			_, err := os.Stat(filepath.Join(f.Dir, "finished"))
			return err == nil
		})
	}()

	peer, err := f.ledger.Commands.OpenCommandWindow(t.Context(), sourceledger.CommandWindowInput{
		ProjectID: testdbseed.DefaultProjectID, Roots: []sourceledger.RootSpec{{ID: "r1", Path: f.Dir}}, SessionID: "peer-session", ToolName: "command",
	})
	testutil.FailErr(t, "open the other session's window", err)
	testutil.FailErr(t, "the other session's build", os.WriteFile(filepath.Join(f.Dir, "Cargo.lock"), []byte("lock\n"), 0o600))
	testutil.FailErr(t, "close the other session's window", peer.Close(t.Context()))
	lock, ok := f.newestEffect(t, "Cargo.lock")
	if !ok || lock.CommandWindowID != peer.ID || lock.SessionID != "peer-session" {
		t.Fatalf("other session's build output = %+v, want its window", lock)
	}

	testutil.FailErr(t, "outside edit", os.WriteFile(filepath.Join(f.Dir, "server.txt"), []byte("a person's edit\n"), 0o600))
	f.forcePass(t, "server.txt")
	edit, ok := f.newestEffect(t, "server.txt")
	if !ok || edit.CommandWindowID != "" || edit.SessionID != "" || edit.Origin != api.SourceChangeOriginExternal {
		t.Fatalf("outside edit = %+v, want it attributed to nobody", edit)
	}
}

func TestProgramWindowACCW04WorkerBranchOpensNone(t *testing.T) {
	f := newWindowFixture(t, sourceledger.Timing{})
	scratchDir := fspath.CanonicalPath(t.TempDir())
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		tc.Source.SourceWorkspaceKind, tc.Identity.WorkerJobID = api.SourceWorkspaceKindWorker, "job-1"
		tc.Source.WorkerBranchRoot, tc.Source.BranchWorkspace = f.Dir, validBranchWorkspace{}
		tc.Host.SessionScratchDir = scratchDir
	}
	outcome := f.run(t, `external -- /bin/sh -c 'echo ran'`)
	if outcome.Status != 0 || outcome.SourceWindow != nil || outcome.Stdout != "ran\n" {
		t.Fatalf("worker outcome = %+v", outcome)
	}
	if opens := f.opener.opens.Load(); opens != 0 {
		t.Fatalf("worker window opens = %d, want 0", opens)
	}
	if rows := f.windowRows(t); rows != 0 {
		t.Fatalf("worker window rows = %d, want 0", rows)
	}
}

// Open views re-read a chat's places when the project signals a change, so a
// scratch folder that a command filled is listed by the time of that signal.
func TestCommandListsTheScratchItFilled(t *testing.T) {
	lead := func(*testing.T, *windowFixture) {}
	cases := []struct {
		name    string
		prepare func(t *testing.T, f *windowFixture)
		file    string
		want    bool
	}{
		{"the chat's command", lead, "notes.md", true},
		{"no window could open", func(_ *testing.T, f *windowFixture) {
			f.opener.before = func(context.Context) error { return errors.New("reconcile unavailable") }
		}, "notes.md", true},
		{"a worker's command", func(t *testing.T, f *windowFixture) {
			testdbseed.InsertChildSession(t, f.Database, "worker-session", f.Session)
			f.Session = "worker-session"
			configure := f.Configure
			f.Configure = func(tc *tools.ToolContext) {
				configure(tc)
				tc.Source.SourceWorkspaceKind, tc.Identity.WorkerJobID = api.SourceWorkspaceKindWorker, "job-1"
				tc.Source.WorkerBranchRoot, tc.Source.BranchWorkspace = f.Dir, validBranchWorkspace{}
			}
		}, "notes.md", true},
		{"program temp only", lead, enginepaths.ProgramTempDirName + "/a.o", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWindowFixture(t, sourceledger.Timing{})
			chat := f.Session
			tc.prepare(t, f)
			anchor, _ := projectroot.OutsideRel(f.ScratchDir)
			listed := func() bool {
				locations, err := f.ledger.ChatLocations(t.Context(), chat)
				return err == nil && slices.ContainsFunc(locations, func(l sourceledger.ChatLocation) bool { return l.Anchor == anchor && l.Available() })
			}
			var signaled atomic.Bool
			t.Cleanup(sourcefeed.SubscribeAll(func(string, string, sourcefeed.Notice) {
				if listed() {
					signaled.Store(true)
				}
			}))
			if outcome := f.run(t, fmt.Sprintf(`external -- /bin/sh -c 'echo notes > %q'`, filepath.Join(f.ScratchDir, tc.file))); outcome.Status != 0 {
				t.Fatalf("outcome = %+v", outcome)
			}
			if listed() != tc.want || signaled.Load() != tc.want {
				t.Fatalf("listed = %t, signaled = %t, want %t", listed(), signaled.Load(), tc.want)
			}
		})
	}
}

type validBranchWorkspace struct{}

func (validBranchWorkspace) ValidateMeta(context.Context) error { return nil }

func (validBranchWorkspace) EnsureParents(context.Context, string) error { return nil }
func (validBranchWorkspace) Watch(func()) func()                         { return func() {} }

func (f *windowFixture) windowRows(t *testing.T) int {
	t.Helper()
	var rows int
	testutil.FailErr(t, "count window rows", f.Database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM source_command_windows`).Scan(&rows))
	return rows
}

func TestProgramWindowACCW05OpenFailureRunsUnobservedOnce(t *testing.T) {
	f := newWindowFixture(t, sourceledger.Timing{})
	f.opener.before = func(context.Context) error { return errors.New("reconcile unavailable") }
	outcome := f.run(t, writeGen+`; external -- /bin/sh -c 'echo second > second.txt'`)
	if outcome.Status != 0 || outcome.SourceWindow == nil || outcome.SourceWindow.ID != "" || !everyFolderMissed(outcome.SourceWindow) {
		t.Fatalf("outcome = %+v, want the program run with an unobserved fact and no window", outcome)
	}
	for _, name := range []string{"gen.txt", "second.txt"} {
		if _, err := os.Stat(filepath.Join(f.Dir, name)); err != nil {
			t.Fatalf("unobserved program did not run: %v", err)
		}
	}
	if opens := f.opener.opens.Load(); opens != 1 {
		t.Fatalf("window opens = %d, want one attempt", opens)
	}
}

func TestProgramWindowACCW09PipelineAndLoopShareOne(t *testing.T) {
	for name, source := range map[string]string{
		"pipeline": `external -- /bin/sh -c 'echo piped; echo a > a.txt' | external -- /bin/sh -c 'cat > b.txt'`,
		"loop":     `for i in 1 2 3 4 5 6 7 8 9 10; do external -- /bin/sh -c "echo $i > f$i.txt"; done`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newWindowFixture(t, sourceledger.Timing{})
			outcome := f.run(t, source)
			if outcome.Status != 0 || outcome.SourceWindow == nil {
				t.Fatalf("outcome = %+v", outcome)
			}
			if opens := f.opener.opens.Load(); opens != 1 {
				t.Fatalf("window opens = %d, want 1", opens)
			}
			paths := []string{"a.txt", "b.txt"}
			if name == "loop" {
				paths = nil
				for i := 1; i <= 10; i++ {
					paths = append(paths, fmt.Sprintf("f%d.txt", i))
				}
			}
			for _, path := range paths {
				f.wantWindowEffect(t, path, outcome.SourceWindow.ID)
			}
			if rows := f.windowRows(t); rows != 1 {
				t.Fatalf("window rows = %d, want 1", rows)
			}
		})
	}
}

func TestProgramWindowIsNotOpenedForAProgramNotFound(t *testing.T) {
	f := newWindowFixture(t, sourceledger.Timing{})
	outcome := f.run(t, `external -- paintedwolf-absent-generator`)
	if opens := f.opener.opens.Load(); opens != 0 || outcome.Status != 127 || outcome.SourceWindow != nil {
		t.Fatalf("window opens = %d, outcome = %+v", opens, outcome)
	}
}

func TestProgramWindowCoversNestedCommands(t *testing.T) {
	f := newWindowFixture(t, sourceledger.Timing{})
	outcome := f.run(t, `timeout 60 /bin/sh -c 'echo a > timed.txt'; nohup /bin/sh -c 'echo b > nohup.txt'`)
	if outcome.Status != 0 || outcome.SourceWindow == nil {
		t.Fatalf("outcome = %+v", outcome)
	}
	if opens := f.opener.opens.Load(); opens != 1 {
		t.Fatalf("window opens = %d, want 1", opens)
	}
	f.wantWindowEffect(t, "timed.txt", outcome.SourceWindow.ID)
	f.wantWindowEffect(t, "nohup.txt", outcome.SourceWindow.ID)
}

// A stage that skipped the wait would create its output while the open is held
// here. A slow host can only miss the mistake, never fail on correct code.
func TestProgramWindowEveryStageWaitsForTheOpen(t *testing.T) {
	f := newWindowFixture(t, sourceledger.Timing{})
	var startedEarly atomic.Bool
	f.opener.before = func(context.Context) error {
		for range 30 {
			entries, err := os.ReadDir(f.Dir)
			if err != nil {
				return err
			}
			if len(entries) != 0 {
				startedEarly.Store(true)
				return nil
			}
			time.Sleep(10 * time.Millisecond)
		}
		return nil
	}
	outcome := f.run(t, `external -- /bin/sh -c 'echo x; echo a > a.txt' | external -- /bin/sh -c 'cat > b.txt' | external -- /bin/sh -c 'cat > c.txt'`)
	if outcome.Status != 0 || outcome.SourceWindow == nil || startedEarly.Load() {
		t.Fatalf("outcome = %+v, started before open = %v", outcome, startedEarly.Load())
	}
	if opens := f.opener.opens.Load(); opens != 1 {
		t.Fatalf("window opens = %d, want 1", opens)
	}
	for _, path := range []string{"a.txt", "b.txt", "c.txt"} {
		f.wantWindowEffect(t, path, outcome.SourceWindow.ID)
	}
}

// Drift to a file with a ledger head before the launch stays out of its window.
func TestProgramWindowDoesNotClaimEarlierDriftToATrackedFile(t *testing.T) {
	f := newWindowFixture(t, sourceledger.Timing{})
	seed := f.run(t, `external -- /bin/sh -c 'echo one > peer.txt'`)
	if seed.SourceWindow == nil {
		t.Fatalf("seed outcome = %+v", seed)
	}
	f.wantWindowEffect(t, "peer.txt", seed.SourceWindow.ID)
	testutil.FailErr(t, "drift before the program", os.WriteFile(filepath.Join(f.Dir, "peer.txt"), []byte("changed"), 0o600))
	outcome := f.run(t, writeGen)
	if outcome.SourceWindow == nil {
		t.Fatalf("outcome = %+v", outcome)
	}
	peer, ok := f.newestEffect(t, "peer.txt")
	if !ok || peer.CommandWindowID != "" || peer.SessionID != "" || peer.Cause != sourceledger.CauseFilesystemReconcile {
		t.Fatalf("earlier drift = %+v, want a plain outside change", peer)
	}
	f.wantWindowEffect(t, "gen.txt", outcome.SourceWindow.ID)
}

// newestEffect reads a path's latest effect across every actor.
func (f *windowFixture) newestEffect(t *testing.T, path string) (sourceledger.Effect, bool) {
	t.Helper()
	walk, err := f.ledger.Walk.QueryWalk(t.Context(), testdbseed.DefaultProjectID, sourceledger.Baseline{}, 200, 0, sourceledger.CommitLens{})
	testutil.FailErr(t, "query walk", err)
	var newest sourceledger.Effect
	found := false
	for _, file := range walk.Files {
		for _, effect := range file.Effects {
			if effect.Path == path && (!found || effect.Ordinal > newest.Ordinal) {
				newest, found = effect, true
			}
		}
	}
	return newest, found
}

// durationClock reports every timer a program asks for.
type durationClock struct {
	*programtest.ManualClock
	requested chan time.Duration
}

func (c durationClock) AfterFunc(d time.Duration, fire func()) func() bool {
	c.requested <- d
	return c.ManualClock.AfterFunc(d, fire)
}

// A launch under timeout waits for the open at most half its time and then runs,
// so a slow open cannot report 124 for a process that never started. The open
// carries on for later launches, and the result says what went unobserved.
func TestTimeoutDoesNotReportExpiryForALaunchTheOpenDelayed(t *testing.T) {
	f := newWindowFixture(t, sourceledger.Timing{})
	clock := durationClock{ManualClock: programtest.NewManualClock(), requested: make(chan time.Duration, 16)}
	f.Runtime.Clock = clock
	release := make(chan struct{})
	resumeOpen := sync.OnceFunc(func() { close(release) })
	defer resumeOpen()
	f.opener.before = func(ctx context.Context) error {
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	done := f.StartCall(t, `timeout 10 /bin/sh -c 'echo a > ran.txt'; echo "status=$?"; `+writeGen)
	for programtest.BeforeReturn(t, done, "the launch's wait timer", clock.requested) != 5*time.Second {
	}
	clock.Advance(5 * time.Second)
	done.AwaitFile(t, filepath.Join(f.Dir, "ran.txt"))
	resumeOpen()
	content, err := done.Result(t)
	testutil.FailErr(t, "run program", err)
	outcome := decodeOutcome(t, content)
	if !strings.Contains(outcome.Stdout, "status=0") {
		t.Fatalf("stdout = %q, want the launch's own status", outcome.Stdout)
	}
	if outcome.SourceWindow == nil || outcome.SourceWindow.ID == "" || !everyFolderMissed(outcome.SourceWindow) {
		t.Fatalf("source window = %+v, want the later window and the unobserved launch", outcome.SourceWindow)
	}
	if opens := f.opener.opens.Load(); opens != 1 {
		t.Fatalf("window opens = %d, want 1", opens)
	}
	f.wantWindowEffect(t, "gen.txt", outcome.SourceWindow.ID)
}

// A launch that ran with no window watching it says so.
func TestProgramResultStatesWhenObservationNeverStarted(t *testing.T) {
	f := newWindowFixture(t, sourceledger.Timing{})
	f.opener.before = func(context.Context) error { return errors.New("window open failed") }
	raw, err := f.Call(t, t.Context(), writeGen)
	testutil.FailErr(t, "run program", err)
	var result struct {
		SourceWindow map[string]any `json:"source_window"`
	}
	testutil.FailErr(t, "decode result", json.Unmarshal([]byte(raw), &result))
	folders, _ := result.SourceWindow["coverage"].([]any)
	if len(result.SourceWindow) != 1 || len(folders) == 0 {
		t.Fatalf("source_window = %v, want only coverage", result.SourceWindow)
	}
	for _, folder := range folders {
		if entry, _ := folder.(map[string]any); entry["coverage"] != "not_observed" || entry["reason"] != "baseline_incomplete" {
			t.Fatalf("source_window = %v, want every folder not observed", result.SourceWindow)
		}
	}
}

const waitForRelease = `touch started; until test -e release; do sleep 0.01; done`

// Every way a program can keep an external process live holds the window: drift
// while it runs is the program's, and drift after it ends is not.
func TestProgramWindowIsActiveWhileAnyLaunchIsLive(t *testing.T) {
	cases := map[string]struct {
		source   string
		launches int
	}{
		"job":        {source: `external -- /bin/sh -c '` + waitForRelease + `' & external -- /bin/sh -c 'true'; wait`, launches: 2},
		"pipeline":   {source: `external -- /bin/sh -c '` + waitForRelease + `' | external -- /bin/sh -c 'cat >/dev/null'`, launches: 2},
		"xargs":      {source: `echo go | xargs -n1 /bin/sh -c '` + waitForRelease + `'`, launches: 2},
		"env":        {source: `env MARK=1 /bin/sh -c '` + waitForRelease + `'`, launches: 1},
		"timeout":    {source: `timeout 60 /bin/sh -c '` + waitForRelease + `'`, launches: 1},
		"nohup":      {source: `nohup /bin/sh -c '` + waitForRelease + `'`, launches: 1},
		"substitute": {source: `out="$(/bin/sh -c '` + waitForRelease + `')"`, launches: 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			gate := make(chan time.Time)
			endSettlePeriod := sync.OnceFunc(func() { close(gate) })
			defer endSettlePeriod()
			f := newWindowFixture(t, sourceledger.Timing{After: func(time.Duration) <-chan time.Time { return gate }})
			done := f.StartCall(t, tc.source+`; until [ -e end ]; do sleep 0.01; done`)
			done.AwaitFile(t, filepath.Join(f.Dir, "started"))
			endSettlePeriod()
			testutil.FailErr(t, "drift during the launch", os.WriteFile(filepath.Join(f.Dir, "during.txt"), []byte("live"), 0o600))
			f.forcePass(t, "during.txt")
			listed := f.ledger.Commands.OpenSessionWindows(testdbseed.DefaultProjectID, f.Session)
			if len(listed) != 1 {
				t.Fatalf("open windows = %+v", listed)
			}
			f.wantWindowEffect(t, "during.txt", listed[0].ID)

			testutil.FailErr(t, "end the launch", os.WriteFile(filepath.Join(f.Dir, "release"), nil, 0o600))
			f.AwaitIdleWindow(t, f.ledger.Commands, done)
			testutil.FailErr(t, "drift after the launch", os.WriteFile(filepath.Join(f.Dir, "after.txt"), []byte("gap"), 0o600))
			f.forcePass(t, "after.txt")
			after, ok := f.newestEffect(t, "after.txt")
			if !ok || after.CommandWindowID != "" || after.SessionID != "" || after.Cause != sourceledger.CauseFilesystemReconcile {
				t.Fatalf("drift after the last launch = %+v, want a plain outside change", after)
			}
			idle := f.ledger.Commands.OpenSessionWindows(testdbseed.DefaultProjectID, f.Session)
			if len(idle) != 1 || idle[0].Active || idle[0].Closing {
				t.Fatalf("open windows after idle drift = %+v, want one idle non-closing window", idle)
			}
			testutil.FailErr(t, "end the program", os.WriteFile(filepath.Join(f.Dir, "end"), nil, 0o600))
			_, err := done.Result(t)
			testutil.FailErr(t, "run program", err)
			if got, want := f.Executions(t)["command"], strings.Repeat("completed;", tc.launches); got != want {
				t.Fatalf("external launch executions = %q, want %q", got, want)
			}
		})
	}
}

// A stop during the open reaches the waiting stage, and settlement abandons
// the open rather than waiting out its budget.
func TestProgramWindowStopDuringOpenAbandonsIt(t *testing.T) {
	f := newWindowFixture(t, sourceledger.Timing{})
	entered := make(chan struct{})
	f.opener.before = func(ctx context.Context) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}
	done := f.StartCall(t, writeGen)
	programtest.BeforeReturn(t, done, "the open began", entered)
	f.Runtime.Supervisor.Stop(f.Session)
	_, _ = done.Result(t)
	if programs := f.Programs(t); len(programs) != 1 || programs[0] != "interrupted" {
		t.Fatalf("program state %v", programs)
	}
	if _, err := os.Stat(filepath.Join(f.Dir, "gen.txt")); !os.IsNotExist(err) {
		t.Fatalf("stopped stage started: %v", err)
	}
}

// A job launching after evaluation ended runs, opens nothing, and leaves the
// result it could not have been part of unchanged.
func TestLaunchAfterEvaluationEndedRunsUnobservedAndOpensNothing(t *testing.T) {
	f := newWindowFixture(t, sourceledger.Timing{})
	outcome := f.run(t, `{ until [ -e go ]; do sleep 0.01; done; `+writeGen+`; touch finished; } &`)
	if outcome.SourceWindow != nil {
		t.Fatalf("outcome = %+v, want no window with no launch by the result", outcome)
	}
	testutil.FailErr(t, "continue the job", os.WriteFile(filepath.Join(f.Dir, "go"), nil, 0o600))
	testutil.WaitFor(t, "the launch finishes", func() bool {
		_, err := os.Stat(filepath.Join(f.Dir, "finished"))
		return err == nil
	})
	if _, err := os.Stat(filepath.Join(f.Dir, "gen.txt")); err != nil {
		t.Fatalf("the late launch did not run: %v", err)
	}
	if opens := f.opener.opens.Load(); opens != 0 {
		t.Fatalf("window opens = %d, want none after evaluation ended", opens)
	}
	if rows := f.windowRows(t); rows != 0 {
		t.Fatalf("window rows = %d, want 0", rows)
	}
}

// A job the program waits on stays observed while the program is parked.
func TestProgramWindowSpansAParkOverAJobItWaitsOn(t *testing.T) {
	f := newWindowFixture(t, sourceledger.Timing{})
	parking := newRecordingParking()
	f.Runtime.Parking, f.Runtime.ParkThreshold = parking, time.Nanosecond
	done := f.StartCall(t, `external -- /bin/sh -c 'echo a > gen.txt; until test -e release; do sleep 0.01; done; echo b > late.txt' &
wait`)
	testutil.WaitFor(t, "the program waits on its job", func() bool {
		return slices.Contains(f.clock.TimersDue(), f.Runtime.ParkThreshold)
	})
	f.clock.Advance(f.Runtime.ParkThreshold)
	raw, err := done.Result(t)
	testutil.FailErr(t, "park program", err)
	if !strings.Contains(raw, `"state":"parked"`) {
		t.Fatalf("parked result %s", raw)
	}
	parked := testutil.Receive(t, "the program parks", parking.parked)
	testutil.WaitFor(t, "the launch writes gen.txt", func() bool {
		_, err := os.Stat(filepath.Join(f.Dir, "gen.txt"))
		return err == nil
	})
	listed := f.ledger.Commands.OpenSessionWindows(testdbseed.DefaultProjectID, f.Session)
	if len(listed) != 1 || listed[0].Closing {
		t.Fatalf("open windows while parked = %+v", listed)
	}
	testutil.FailErr(t, "release job", os.WriteFile(filepath.Join(f.Dir, "release"), nil, 0o600))
	settled := testutil.Receive(t, "parked program settles", parked.settled)
	testutil.FailErr(t, "settle parked program", settled.err)
	outcome := decodeOutcome(t, settled.result)
	if outcome.SourceWindow == nil || outcome.SourceWindow.ID != listed[0].ID || !outcome.SourceWindow.Settled {
		t.Fatalf("final outcome %s", settled.result)
	}
	f.wantWindowEffect(t, "gen.txt", listed[0].ID)
	f.wantWindowEffect(t, "late.txt", listed[0].ID)
}

// A program that parks keeps its window across the park, and its final result
// states it.
func TestProgramWindowSpansAPark(t *testing.T) {
	f := newWindowFixture(t, sourceledger.Timing{})
	parking := newRecordingParking()
	f.Runtime.Parking, f.Runtime.ParkThreshold = parking, time.Nanosecond
	raw, err := f.Call(t, t.Context(), writeGen+`; sleep 60`)
	testutil.FailErr(t, "park program", err)
	if !strings.Contains(raw, `"state":"parked"`) {
		t.Fatalf("parked result %s", raw)
	}
	parked := testutil.Receive(t, "the program parks", parking.parked)
	testutil.WaitFor(t, "the launch writes gen.txt", func() bool {
		_, err := os.Stat(filepath.Join(f.Dir, "gen.txt"))
		return err == nil
	})
	listed := f.ledger.Commands.OpenSessionWindows(testdbseed.DefaultProjectID, f.Session)
	if len(listed) != 1 || listed[0].Closing {
		t.Fatalf("open windows while parked = %+v", listed)
	}
	final := parked.park.Interrupt(t.Context()).Result
	testutil.FailErr(t, "settle parked program", testutil.Receive(t, "parked program settles", parked.settled).err)
	outcome := decodeOutcome(t, final)
	if outcome.SourceWindow == nil || outcome.SourceWindow.ID != listed[0].ID || !outcome.SourceWindow.Settled {
		t.Fatalf("final outcome %s", final)
	}
	f.wantWindowEffect(t, "gen.txt", listed[0].ID)
}

// A person's edit while a program is parked after its last external process is
// no part of that program's window, whether the file had a ledger head or not.
func TestOutsideEditDuringAParkIsNotAttributedToTheProgram(t *testing.T) {
	gate := make(chan time.Time)
	f := newWindowFixture(t, sourceledger.Timing{After: func(time.Duration) <-chan time.Time { return gate }})
	parking := newRecordingParking()
	f.Runtime.Parking, f.Runtime.ParkThreshold = parking, time.Nanosecond
	raw, err := f.Call(t, t.Context(), writeGen+`; sleep 60`)
	testutil.FailErr(t, "park program", err)
	if !strings.Contains(raw, `"state":"parked"`) {
		t.Fatalf("parked result %s", raw)
	}
	parked := testutil.Receive(t, "the program parks", parking.parked)
	// The program parks at once, and a window is idle before its first launch too.
	testutil.WaitFor(t, "the command writes", func() bool {
		_, err := os.Stat(filepath.Join(f.Dir, "gen.txt"))
		return err == nil
	})
	close(gate)
	windowID := f.AwaitIdleWindow(t, f.ledger.Commands, nil)
	f.wantWindowEffect(t, "gen.txt", windowID)

	for path, content := range map[string]string{"notes.md": "a person's note\n", "gen.txt": "a person's edit\n"} {
		testutil.FailErr(t, "outside edit", os.WriteFile(filepath.Join(f.Dir, path), []byte(content), 0o600))
	}
	f.forcePass(t, "notes.md", "gen.txt")

	final := parked.park.Interrupt(t.Context()).Result
	testutil.FailErr(t, "settle parked program", testutil.Receive(t, "parked program settles", parked.settled).err)
	outcome := decodeOutcome(t, final)
	if outcome.SourceWindow == nil || outcome.SourceWindow.ID != windowID || !outcome.SourceWindow.Settled {
		t.Fatalf("final outcome %s", final)
	}
	for _, path := range []string{"notes.md", "gen.txt"} {
		effect, ok := f.newestEffect(t, path)
		if !ok || effect.CommandWindowID != "" || effect.SessionID != "" || effect.Origin != api.SourceChangeOriginExternal {
			t.Fatalf("%s effect = %+v, want a plain outside change", path, effect)
		}
	}
}

// A process that starts after a gap brings the window back without taking the gap.
func TestLaunchAfterAGapDoesNotClaimTheGap(t *testing.T) {
	gate := make(chan time.Time)
	endSettlePeriod := sync.OnceFunc(func() { close(gate) })
	defer endSettlePeriod()
	f := newWindowFixture(t, sourceledger.Timing{After: func(time.Duration) <-chan time.Time { return gate }})
	done := f.StartCall(t, writeGen+`; until [ -e go ]; do sleep 0.01; done; external -- /bin/sh -c 'echo second > second.txt'`)
	done.AwaitFile(t, filepath.Join(f.Dir, "gen.txt"))
	endSettlePeriod()
	windowID := f.AwaitIdleWindow(t, f.ledger.Commands, done)
	testutil.FailErr(t, "write during the gap", os.WriteFile(filepath.Join(f.Dir, "gap.txt"), []byte("gap"), 0o600))
	testutil.FailErr(t, "continue the program", os.WriteFile(filepath.Join(f.Dir, "go"), nil, 0o600))
	content, err := done.Result(t)
	testutil.FailErr(t, "run program", err)
	outcome := decodeOutcome(t, content)
	if outcome.SourceWindow == nil || outcome.SourceWindow.ID != windowID || anyFolderNotObserved(outcome.SourceWindow) {
		t.Fatalf("outcome = %+v", outcome)
	}
	f.wantWindowEffect(t, "second.txt", windowID)
	if gap, ok := f.newestEffect(t, "gap.txt"); !ok || gap.CommandWindowID != "" || gap.SessionID != "" {
		t.Fatalf("gap effect = %+v, want a plain outside change", gap)
	}
	if opens := f.opener.opens.Load(); opens != 1 {
		t.Fatalf("window opens = %d, want the one window re-anchored", opens)
	}
}

// everyFolderMissed reports whether a fact states each folder it lists as not
// observed for want of a baseline, as after a launch the window did not watch.
func everyFolderMissed(fact *hostcmd.SourceWindow) bool {
	if fact == nil || len(fact.Coverage) == 0 {
		return false
	}
	for _, folder := range fact.Coverage {
		if folder.Coverage != "not_observed" || folder.Reason != "baseline_incomplete" {
			return false
		}
	}
	return true
}

func anyFolderNotObserved(fact *hostcmd.SourceWindow) bool {
	for _, folder := range fact.Coverage {
		if folder.Coverage == "not_observed" {
			return true
		}
	}
	return false
}

func TestPublishedNoChangeWindowSurvivesSettlementAndRestart(t *testing.T) {
	gate := make(chan time.Time)
	var done sync.Once
	release := func() { done.Do(func() { close(gate) }) }
	defer release()
	f := newWindowFixture(t, sourceledger.Timing{After: func(time.Duration) <-chan time.Time { return gate }})
	out := &tools.ToolInvocationOut{}
	var callID string
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		callID = tc.Identity.ToolCallID
		tc.Effects.Out = out
	}
	f.continuousCoverage.Store(true)
	repochangetest.Watch(t, f.Dir)
	t.Cleanup(func() { repochange.CloseRoot(f.Dir) })
	result := f.run(t, `external -- /bin/sh -c 'true'`)
	if result.Status != 0 || result.SourceWindow == nil || len(out.CardFacts) == 0 {
		t.Fatalf("no-change command result = %+v, facts = %+v", result, out.CardFacts)
	}
	window := result.SourceWindow.ID
	if len(out.CardFacts[0].SourceWindows) != 1 || out.CardFacts[0].SourceWindows[0] != window {
		t.Fatalf("unsettled result facts = %+v", out.CardFacts)
	}
	// Publish after settlement to exercise the race between terminal pruning
	// and persistence of the pending result.
	release()
	testutil.AwaitClosed(t, "no-change window settles", f.opener.last.Load().Settled())
	ctx := t.Context()
	msg := api.Message{ID: "receipt", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
		Tool: "command", ToolCallID: callID, CardFacts: out.CardFacts,
	}}
	sessions := store.NewSQL(f.Database)
	testutil.FailErr(t, "publish command receipt", sessions.Transcript.AppendMessages(ctx, f.Session, msg))
	var path string
	testutil.FailErr(t, "locate database", f.Database.QueryRowContext(ctx, "SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&path))
	testutil.FailErr(t, "close database", f.Database.Close())
	reopened := testdbfixture.OpenPath(t, path)
	fresh := sourceledger.New(reopened, t.TempDir(), sourceledger.Timing{})
	testutil.FailErr(t, "recover settled windows", fresh.Commands.RecoverInterruptedWindows(ctx))
	chat := store.NewSQL(reopened)
	stored, err := chat.Transcript.GetMessage(ctx, f.Session, msg.ID)
	testutil.FailErr(t, "reopen receipt", err)
	ids := stored.ToolResult.CardFacts[0].SourceWindows
	windows, err := fresh.Commands.CommandWindows(ctx, ids)
	testutil.FailErr(t, "resolve stored observation", err)
	got, ok := windows[window]
	if !ok || got.State != api.SourceCommandWindowEnded || len(got.Coverage) == 0 {
		t.Fatalf("reopened observation = %+v", got)
	}
	for _, folder := range got.Coverage {
		if folder.State != api.SourceWindowCoverageComplete {
			t.Fatalf("unexpected observation gap %+v", folder)
		}
	}
	var objects int
	testutil.FailErr(t, "count pinned objects", reopened.QueryRowContext(ctx, "SELECT count(*) FROM source_command_window_objects WHERE window_id = ?", window).Scan(&objects))
	if objects != 0 {
		t.Fatalf("pinned objects = %d", objects)
	}
	testutil.FailErr(t, "delete chat", chat.Sessions.Delete(ctx, f.Session))
	collected, err := db.New(reopened).DeleteUnreferencedEndedSourceCommandWindows(ctx)
	testutil.FailErr(t, "collect deleted chat observations", err)
	if collected != 1 {
		t.Fatalf("collected windows = %d, want 1", collected)
	}
}

func walkRecordedPaths(walk sourceledger.WalkResult) map[string]bool {
	out := map[string]bool{}
	for _, file := range walk.Files {
		for _, eff := range file.Effects {
			out[eff.Path] = true
		}
	}
	return out
}

func assertDiskFileContains(t *testing.T, path, wantSubstr string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read disk file "+path, err)
	if !strings.Contains(string(raw), wantSubstr) {
		t.Fatalf("disk file %s = %q, want substring %q", path, string(raw), wantSubstr)
	}
}

func TestProgramExplicitDataSubfolderConfinedEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test uses /bin/sh")
	}
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)

	cat, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load bundled sensitivepath", err)
	releaseProtected := sourcescope.RegisterProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { _ = releaseProtected(context.Background()) })

	base := filepath.Join(home, "outside-base")
	target := filepath.Join(base, "target-proj")
	sibling := filepath.Join(base, "unrelated-sibling")
	ordinaryOutside := filepath.Join(home, "ordinary-outside")
	for _, dir := range []string{target, sibling, ordinaryOutside} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(dir, 0o700))
	}

	f := newWindowFixture(t, sourceledger.Timing{})
	outsideID, err := db.New(f.ledger.LedgerDB()).GetProjectOutsideRootID(t.Context(), testdbseed.DefaultProjectID)
	testutil.FailErr(t, "read outside root id", err)

	standingGrants := []string{target, sibling}
	f.Runtime.Executor.Boundary.SetSessionWriteRootOverlay(func(context.Context, string, string) []string {
		return append([]string(nil), standingGrants...)
	})
	baseConfigure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		baseConfigure(tc)
		tc.Source.OutsideRoot = projectroot.OutsideRef(outsideID)
	}
	f.Runtime.Executor.Boundary.SetWriteRootPreflight(func(_ context.Context, _ string, _ map[string]any, _ tools.ToolContext, root string) (toolexecution.PathPreflightResult, error) {
		subj, err := pathgrant.CapabilityRequestSubject(root, pathgrant.AccessWrite)
		if err != nil {
			return toolexecution.PathPreflightResult{}, err
		}
		return toolexecution.PathPreflightResult{Authorized: true, ValidatedSubject: &subj}, nil
	})

	logPath := filepath.Join(target, "run.log")
	sidePath := filepath.Join(target, "summary.txt")
	siblingPath := filepath.Join(sibling, "noise.txt")

	script1 := fmt.Sprintf(
		`external -- /bin/sh -c 'i=0; while [ $i -lt 3313 ]; do echo "line $i"; i=$((i+1)); done > %q; echo side-payload > %q; echo sibling-noise > %q'`,
		logPath, sidePath, siblingPath,
	)
	raw1, err := f.CallArgs(t, t.Context(), map[string]any{
		"command":            script1,
		"capability_request": map[string]any{"write_root": target},
	})
	testutil.FailErr(t, "call 1 with explicit write_root", err)
	if out1 := decodeOutcome(t, raw1); out1.Status != 0 {
		t.Fatalf("call 1 exit status = %d (stderr=%q), want 0", out1.Status, out1.Stderr)
	}
	assertDiskFileContains(t, logPath, "line 3312")
	assertDiskFileContains(t, sidePath, "side-payload")
	assertDiskFileContains(t, siblingPath, "sibling-noise")

	walk1, err := f.ledger.Walk.QueryWalk(t.Context(), testdbseed.DefaultProjectID, sourceledger.Baseline{Kind: sourceledger.BaselineSession, SessionID: f.Session}, 100, 0, sourceledger.CommitLens{})
	testutil.FailErr(t, "walk after call 1", err)
	recorded1 := walkRecordedPaths(walk1)
	logRel, _ := projectroot.OutsideRel(logPath)
	sideRel, _ := projectroot.OutsideRel(sidePath)
	siblingRel, _ := projectroot.OutsideRel(siblingPath)
	if !recorded1[logRel] || !recorded1[sideRel] {
		t.Fatalf("call 1 missing in-scope files: got %v, want %q and %q", recorded1, logRel, sideRel)
	}
	if recorded1[siblingRel] {
		t.Fatalf("call 1 leaked ambient sibling %q into source history: %v", siblingRel, recorded1)
	}

	standingGrants = append(standingGrants, ordinaryOutside, target)
	afterTarget := filepath.Join(target, "after-no-decl.log")
	afterSibling := filepath.Join(sibling, "after-noise.txt")
	ordinaryFile := filepath.Join(ordinaryOutside, "ordinary.txt")
	script2 := fmt.Sprintf(
		`external -- /bin/sh -c 'echo after-payload > %q; echo noise2 > %q; echo ordinary-ok > %q'`,
		afterTarget, afterSibling, ordinaryFile,
	)
	raw2, err := f.CallArgs(t, t.Context(), map[string]any{"command": script2})
	testutil.FailErr(t, "call 2 without write_root", err)
	if out2 := decodeOutcome(t, raw2); out2.Status != 0 {
		t.Fatalf("call 2 exit status = %d (stderr=%q), want 0", out2.Status, out2.Stderr)
	}
	assertDiskFileContains(t, afterTarget, "after-payload")
	assertDiskFileContains(t, afterSibling, "noise2")
	assertDiskFileContains(t, ordinaryFile, "ordinary-ok")

	walk2, err := f.ledger.Walk.QueryWalk(t.Context(), testdbseed.DefaultProjectID, sourceledger.Baseline{Kind: sourceledger.BaselineSession, SessionID: f.Session}, 100, 0, sourceledger.CommitLens{})
	testutil.FailErr(t, "walk after call 2", err)
	recorded2 := walkRecordedPaths(walk2)
	afterRel, _ := projectroot.OutsideRel(afterTarget)
	afterSibRel, _ := projectroot.OutsideRel(afterSibling)
	ordinaryRel, _ := projectroot.OutsideRel(ordinaryFile)
	if recorded2[ordinaryRel] || recorded2[afterRel] || recorded2[afterSibRel] {
		t.Fatalf("call 2 without write_root leaked standing-grant files into source history: %v", recorded2)
	}

	reusedOrdinary := filepath.Join(ordinaryOutside, "reused-declared.txt")
	script2b := fmt.Sprintf(`external -- /bin/sh -c 'echo reused-ok > %q'`, reusedOrdinary)
	raw2b, err := f.CallArgs(t, t.Context(), map[string]any{
		"command":            script2b,
		"capability_request": map[string]any{"write_root": ordinaryOutside},
	})
	testutil.FailErr(t, "call 2b reusing standing ordinary grant with explicit write_root", err)
	if out2b := decodeOutcome(t, raw2b); out2b.Status != 0 {
		t.Fatalf("call 2b exit status = %d (stderr=%q), want 0", out2b.Status, out2b.Stderr)
	}
	assertDiskFileContains(t, reusedOrdinary, "reused-ok")
	walk2b, err := f.ledger.Walk.QueryWalk(t.Context(), testdbseed.DefaultProjectID, sourceledger.Baseline{Kind: sourceledger.BaselineSession, SessionID: f.Session}, 100, 0, sourceledger.CommitLens{})
	testutil.FailErr(t, "walk after call 2b", err)
	reusedRel, _ := projectroot.OutsideRel(reusedOrdinary)
	if !walkRecordedPaths(walk2b)[reusedRel] {
		t.Fatalf("call 2b declared write reusing standing ordinary grant %q not recorded: %v", reusedRel, walkRecordedPaths(walk2b))
	}

	partialPath := filepath.Join(target, "partial.log")
	script3 := fmt.Sprintf(`external -- /bin/sh -c 'echo partial-data > %q; exit 1'`, partialPath)
	raw3, err := f.CallArgs(t, t.Context(), map[string]any{
		"command":            script3,
		"capability_request": map[string]any{"write_root": target},
	})
	testutil.FailErr(t, "call 3 failed command with partial write", err)
	if out3 := decodeOutcome(t, raw3); out3.Status != 1 {
		t.Fatalf("call 3 exit status = %d, want 1", out3.Status)
	}
	assertDiskFileContains(t, partialPath, "partial-data")

	walk3, err := f.ledger.Walk.QueryWalk(t.Context(), testdbseed.DefaultProjectID, sourceledger.Baseline{Kind: sourceledger.BaselineSession, SessionID: f.Session}, 100, 0, sourceledger.CommitLens{})
	testutil.FailErr(t, "walk after call 3", err)
	partialRel, _ := projectroot.OutsideRel(partialPath)
	if !walkRecordedPaths(walk3)[partialRel] {
		t.Fatalf("failed command partial write %q not recorded in history (got %v)", partialRel, walkRecordedPaths(walk3))
	}
}

func TestProgramWindowWorkerExplicitOutsideTargetOpensOutsideOnlyWindow(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	f := newWindowFixture(t, sourceledger.Timing{})
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	cat, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load bundled sensitivepath", err)
	releaseProtected := sourcescope.RegisterProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { _ = releaseProtected(context.Background()) })

	outsideID, err := db.New(f.ledger.LedgerDB()).GetProjectOutsideRootID(t.Context(), testdbseed.DefaultProjectID)
	testutil.FailErr(t, "read outside root id", err)
	rootSess := f.Session
	workerSess := "worker-sess-1"
	testdbseed.InsertChildSession(t, f.Database, workerSess, rootSess)
	f.Session = workerSess
	workerBranch := fspath.CanonicalPath(t.TempDir())
	scratchDir := fspath.CanonicalPath(f.ScratchDir)
	target := filepath.Join(home, "outside-worker", "worker-explicit-target")
	testutil.FailErr(t, "mkdir worker target", os.MkdirAll(target, 0o700))

	f.Runtime.Executor.Boundary.SetSessionWriteRootOverlay(func(context.Context, string, string) []string {
		return []string{target}
	})
	f.Runtime.Executor.Boundary.SetWriteRootPreflight(func(_ context.Context, _ string, _ map[string]any, _ tools.ToolContext, root string) (toolexecution.PathPreflightResult, error) {
		subj, err := pathgrant.CapabilityRequestSubject(root, pathgrant.AccessWrite)
		if err != nil {
			return toolexecution.PathPreflightResult{}, err
		}
		return toolexecution.PathPreflightResult{Authorized: true, ValidatedSubject: &subj}, nil
	})
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		tc.Identity.SessionID = workerSess
		tc.Identity.ParentSessionID = rootSess
		tc.Identity.RootSessionID = rootSess
		tc.Identity.WorkerJobID = "job-worker-explicit"
		tc.Source.OutsideRoot = projectroot.OutsideRef(outsideID)
		tc.Source.SourceWorkspaceKind = api.SourceWorkspaceKindWorker
		tc.Source.WorkerBranchRoot = workerBranch
		tc.Source.WorkerSourceRoots = []string{f.Dir}
		tc.Source.WorkerViewBoundary = func() confine.ViewBoundary {
			return confine.ViewBoundary{ReopenedPaths: []string{workerBranch}}
		}
		tc.Source.BranchWorkspace = validBranchWorkspace{}
	}

	outFile := filepath.Join(target, "worker-out.txt")
	overlayFile := filepath.Join(workerBranch, "overlay-only.txt")
	scratchFile := filepath.Join(scratchDir, "scratch-only.txt")
	script := fmt.Sprintf(
		`external -- /bin/sh -c 'set -e; echo from-worker > %q; echo overlay > %q; echo scratch > %q'`,
		outFile, overlayFile, scratchFile,
	)
	raw, err := f.CallArgs(t, t.Context(), map[string]any{
		"command":            script,
		"capability_request": map[string]any{"write_root": target},
	})
	testutil.FailErr(t, "worker call with explicit write_root", err)
	outcome := decodeOutcome(t, raw)
	if outcome.Status != 0 || outcome.SourceWindow == nil || outcome.SourceWindow.ID == "" {
		t.Fatalf("worker outside-only outcome = %+v, want status 0 and settled window", outcome)
	}
	assertDiskFileContains(t, outFile, "from-worker")
	assertDiskFileContains(t, overlayFile, "overlay")
	assertDiskFileContains(t, scratchFile, "scratch")

	// Coverage must only name the explicit outside target, never the overlay root or scratch.
	for _, cov := range outcome.SourceWindow.Coverage {
		if cov.Folder == workerBranch || cov.Folder == f.Dir || cov.Folder == scratchDir {
			t.Fatalf("worker outside-only window unexpectedly covered %q: %+v", cov.Folder, outcome.SourceWindow.Coverage)
		}
	}
	var winSessID, opSessID, jobID, fileID, recordedPath string
	testutil.FailErr(t, "query worker window effect", f.Database.QueryRowContext(t.Context(),
		`SELECT w.session_id, o.session_id, o.job_id, e.file_id, e.path
		 FROM source_effects e
		 JOIN source_operations o ON o.id = e.operation_id
		 JOIN source_command_windows w ON w.id = o.command_window_id
		 WHERE o.command_window_id = ?`, outcome.SourceWindow.ID).Scan(&winSessID, &opSessID, &jobID, &fileID, &recordedPath))
	wantRel, _ := projectroot.OutsideRel(outFile)
	if winSessID != workerSess || opSessID != rootSess || jobID != "job-worker-explicit" || fileID == "" || recordedPath != wantRel {
		t.Fatalf("worker effect = (win_sess=%q, op_sess=%q, job=%q, file_id=%q, path=%q), want (%q, %q, job-worker-explicit, non-empty, %q)",
			winSessID, opSessID, jobID, fileID, recordedPath, workerSess, rootSess, wantRel)
	}
	var totalEffects int
	testutil.FailErr(t, "count worker window effects", f.Database.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM source_effects e
		 JOIN source_operations o ON o.id = e.operation_id
		 WHERE o.command_window_id = ?`, outcome.SourceWindow.ID).Scan(&totalEffects))
	if totalEffects != 1 {
		t.Fatalf("worker outside-only window recorded %d effects (expected only explicit target, no overlay or scratch)", totalEffects)
	}
	rootRefs, err := db.New(f.ledger.LedgerDB()).ListSourceChatFiles(t.Context(), rootSess)
	testutil.FailErr(t, "list parent root chat files", err)
	if len(rootRefs) != 1 || rootRefs[0].FileID != fileID {
		t.Fatalf("parent chat references = %+v, want 1 reference for file_id %q", rootRefs, fileID)
	}
}
