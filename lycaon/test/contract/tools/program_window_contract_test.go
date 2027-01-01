package contract

import (
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"

	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/toolfixture"
)

type countingWindowOpener struct {
	sourceledger.CommandWindowOpener
	opens atomic.Int32
}

func (o *countingWindowOpener) OpenCommandWindow(ctx context.Context, in sourceledger.CommandWindowInput) (*sourceledger.OpenCommandWindow, error) {
	o.opens.Add(1)
	return o.CommandWindowOpener.OpenCommandWindow(ctx, in)
}

// windowProgramRepo runs public programs in a repository with three commits,
// over real native owners and a real source ledger.
func windowProgramRepo(t *testing.T) (*toolfixture.ProgramFixture, *countingWindowOpener) {
	t.Helper()

	repochangetest.Acquire(t)
	f := toolfixture.NewProgramFixture(t)
	ledger := f.Seed.AttachLedger(t, sourceledger.Timing{})
	dir := f.Seed.Dir
	gittest.Init(t, dir)
	for _, content := range []string{"one\n", "two\n", "three\n"} {
		contractcheck.FailErr(t, "write tracked file", os.WriteFile(filepath.Join(dir, "a.txt"), []byte(content), 0o644))
		gittest.CommitAll(t, dir, "Change")
	}
	return f, &countingWindowOpener{CommandWindowOpener: ledger.Commands}
}

func TestProgramWindowACCW08NativeProgramOpensNone(t *testing.T) {
	f, opener := windowProgramRepo(t)
	tc := gitProgramContext(f.Seed.Dir)
	tc.Identity.Agent = ""
	tc.Source.Commands = opener
	out, err := f.Invoke(t, `cat a.txt; grep three a.txt; git status --porcelain; sed -i s/three/four/ a.txt; echo done`, tc)
	contractcheck.FailErr(t, "invoke native program", err)
	if out.Status != 0 || out.Refusal != nil || out.SourceWindow != nil {
		t.Fatalf("native outcome = %+v", out)
	}
	if opens := opener.opens.Load(); opens != 0 {
		t.Fatalf("native window opens = %d, want 0", opens)
	}
	edited, err := os.ReadFile(filepath.Join(f.Seed.Dir, "a.txt"))
	contractcheck.FailErr(t, "read edited file", err)
	if string(edited) != "four\n" {
		t.Fatalf("sed -i result = %q", edited)
	}
}

// Host utilities that run a command operand dispatch it through the program's
// own launch door, so nesting never opens a second window.
func TestProgramWindowNestedDispatchOpensOne(t *testing.T) {
	f, opener := windowProgramRepo(t)
	tc := gitProgramContext(f.Seed.Dir)
	tc.Identity.Agent = ""
	tc.Source.Commands = opener
	out, err := f.Invoke(t, `printf 'x\ny\n' | xargs -n1 /bin/sh -c 'echo $0 > $0.txt'
env MARK=1 /bin/sh -c 'echo c > c.txt'
git bisect start HEAD HEAD~2 && git bisect run /bin/sh -c 'exit 0'
git bisect reset`, tc)
	contractcheck.FailErr(t, "invoke nested program", err)
	if out.Refusal != nil || out.SourceWindow == nil {
		t.Fatalf("nested outcome = %+v", out)
	}
	if opens := opener.opens.Load(); opens != 1 {
		t.Fatalf("nested window opens = %d, want 1", opens)
	}
	for _, name := range []string{"x.txt", "y.txt", "c.txt"} {
		if _, err := os.Stat(filepath.Join(f.Seed.Dir, name)); err != nil {
			t.Fatalf("nested command did not run: %v (%+v)", err, out)
		}
	}
}

// Once a program's window has settled, its changes are in the record. A window is
// observation, not authorship, so the actor stays external and the row says that
// it came during the session's command. The read's own wait is bounded by wall
// time, so it follows the window's settled signal instead of racing that budget.
func TestAProgramsChangesAreRecordedAsDuringTheCommand(t *testing.T) {

	repochangetest.Acquire(t)
	f := toolfixture.NewProgramFixture(t)
	// The settle period after the program exits ends on the test's signal, not
	// on a real clock racing the read's settle budget.
	settlePeriod := make(chan time.Time)
	ledger := f.Seed.AttachLedger(t, sourceledger.Timing{After: func(time.Duration) <-chan time.Time { return settlePeriod }})
	dir := f.Seed.Dir
	gittest.Init(t, dir)
	contractcheck.FailErr(t, "write tracked file", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o644))
	gittest.CommitAll(t, dir, "Start")

	tc := gitProgramContext(dir)
	tc.Identity.Agent = ""
	tc.Identity.ProjectID, tc.Identity.SessionID = testdbseed.DefaultProjectID, f.Seed.Session
	tc.Source.Commands = ledger.Commands
	tc.Source.History = tools.SourceHistory{Files: ledger.History, Comparison: ledger.Comparisons, Git: ledger.Git, Authorship: ledger.Walk, Windows: ledger.Commands}
	_, err := ledger.Checkpoints.CreateStructuralCheckpoint(t.Context(), sourceledger.StructuralCheckpointInput{
		ProjectID: tc.Identity.ProjectID, Kind: sourceledger.CheckpointTurn, Label: "Turn start", SessionID: tc.Identity.SessionID, Turn: 1,
	})
	contractcheck.FailErr(t, "create turn checkpoint", err)

	out, err := f.Invoke(t, `/bin/sh -c 'echo made > gen.txt'`, tc)
	contractcheck.FailErr(t, "invoke generator", err)
	if out.Status != 0 || out.SourceWindow == nil {
		t.Fatalf("generator outcome = %+v", out)
	}
	windows := ledger.Commands.OpenSessionWindows(tc.Identity.ProjectID, tc.Identity.SessionID)
	for _, window := range windows {
		if !window.Closing {
			t.Fatalf("window %s still running after the program returned", window.ID)
		}
	}
	close(settlePeriod)
	for _, window := range windows {
		testutil.AwaitClosed(t, "program window "+window.ID+" settles", window.Settled)
	}
	root := tc.Source.Roots[0]
	readers := &recordrelations.Readers{}
	sourcerelations.BindRoot(readers, sourcerelations.RootConfig{
		ProjectID: tc.Identity.ProjectID, SessionID: tc.Identity.SessionID, Root: root, AllRoots: tc.Source.Roots,
		Branch: sourcebranch.Trunk, History: tc.Source.History,
		Readable: func(context.Context) (func(string) bool, error) { return func(string) bool { return true }, nil },
	})
	rows, gaps, err := readers.SourceChanges(t.Context(), recordrelations.Request{})
	contractcheck.FailErr(t, "source_changes", err)
	if len(gaps) > 0 {
		t.Fatalf("gaps = %+v, want the program settled", gaps)
	}
	for _, row := range rows {
		if row.Path == "gen.txt" {
			if row.Actor != "external" || row.DuringYourCommand != 1 {
				t.Fatalf("generated row = %+v, want a change by a program during this session's command", row)
			}
			return
		}
	}
	t.Fatalf("rows = %+v, want gen.txt", rows)
}

// A bisect check is one of the program's external processes, so the window is
// active while it runs.
func TestGitBisectRunHoldsTheWindowWhileItsCheckRuns(t *testing.T) {

	repochangetest.Acquire(t)
	f := toolfixture.NewProgramFixture(t)
	ledger := f.Seed.AttachLedger(t, sourceledger.Timing{})
	dir := f.Seed.Dir
	gittest.Init(t, dir)
	for _, content := range []string{"one\n", "two\n", "three\n"} {
		contractcheck.FailErr(t, "write tracked file", os.WriteFile(filepath.Join(dir, "a.txt"), []byte(content), 0o644))
		gittest.CommitAll(t, dir, "Change")
	}
	tc := gitProgramContext(dir)
	tc.Identity.Agent = ""
	tc.Source.Commands = ledger.Commands
	done := make(chan error, 1)
	go func() {
		defer close(done)
		out, err := f.Invoke(t, `git bisect start HEAD HEAD~2 && git bisect run /bin/sh -c ': > started || exit 1; until test -e release; do sleep 0.01; done' && git bisect reset`, tc)
		if err == nil && (out.Status != 0 || out.Refusal != nil) {
			err = fmt.Errorf("bisect status %d, refusal %+v, stderr %q", out.Status, out.Refusal, out.Stderr)
		}
		done <- err
	}()
	t.Cleanup(func() { _ = os.WriteFile(filepath.Join(dir, "release"), nil, 0o600) })
	testutil.WaitFor(t, "the bisect check starts", func() bool {
		select {
		case err := <-done:
			t.Fatalf("bisect finished before its check started: %v", err)
		default:
		}
		_, err := os.Stat(filepath.Join(dir, "started"))
		return err == nil
	})
	contractcheck.FailErr(t, "drift during the check", os.WriteFile(filepath.Join(dir, "during.txt"), []byte("live"), 0o644))
	contractcheck.FailErr(t, "pass during the check", ledger.Inventory.EnsureInventory(t.Context(), sourceledger.InventoryRequest{
		ProjectID: testdbseed.DefaultProjectID, Roots: []sourceledger.RootSpec{{ID: "r1", Path: dir}}, Force: true, Wait: true,
	}))
	walk, err := ledger.Walk.QueryWalk(t.Context(), testdbseed.DefaultProjectID, sourceledger.Baseline{}, 200, 0, sourceledger.CommitLens{})
	contractcheck.FailErr(t, "read walk", err)
	attributed := false
	for _, file := range walk.Files {
		for _, effect := range file.Effects {
			attributed = attributed || (effect.Path == "during.txt" && effect.CommandWindowID != "")
		}
	}
	if !attributed {
		t.Fatalf("drift during the check not attributed: %+v", walk.Files)
	}
	contractcheck.FailErr(t, "release the check", os.WriteFile(filepath.Join(dir, "release"), nil, 0o644))
	contractcheck.FailErr(t, "run bisect", testutil.Receive(t, "bisect result", done))
}
