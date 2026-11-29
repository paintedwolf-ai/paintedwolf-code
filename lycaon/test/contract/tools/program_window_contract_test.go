package contract

import (
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"

	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/survey"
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
	start := time.Now()
	f := toolfixture.NewProgramFixture(t)
	programElapsed := time.Since(start)
	start = time.Now()
	ledger := f.Seed.AttachLedger(t, sourceledger.Timing{})
	ledgerElapsed := time.Since(start)
	start = time.Now()
	dir := f.Seed.Dir
	gittest.Init(t, dir)
	for _, content := range []string{"one\n", "two\n", "three\n"} {
		contractcheck.FailErr(t, "write tracked file", os.WriteFile(filepath.Join(dir, "a.txt"), []byte(content), 0o644))
		gittest.CommitAll(t, dir, "Change")
	}
	t.Logf("TE05 program fixture=%s ledger attachment=%s repository history=%s", programElapsed, ledgerElapsed, time.Since(start))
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
	start := time.Now()
	f, opener := windowProgramRepo(t)
	tc := gitProgramContext(f.Seed.Dir)
	tc.Identity.Agent = ""
	tc.Source.Commands = opener
	fixtureElapsed := time.Since(start)
	start = time.Now()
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
	t.Logf("TE05 fixture=%s nested dispatch and verify=%s", fixtureElapsed, time.Since(start))
}

// A program's window has settled by the time the overview reads, so its effects
// list with their window. A window is observation, not authorship, so the actor stays external.
func TestSourceHistoryOverviewACCW02ProgramEffectsListSettled(t *testing.T) {

	repochangetest.Acquire(t)
	f := toolfixture.NewProgramFixture(t)
	ledger := f.Seed.AttachLedger(t, sourceledger.Timing{})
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
	tool := &survey.SourceHistoryTool{Boundary: f.Seed.Boundary}
	raw, err := tool.Run(t.Context(), map[string]any{}, tc)
	contractcheck.FailErr(t, "source_history()", err)
	var overview struct {
		Files []struct {
			Path     string `json:"path"`
			Actor    string `json:"actor"`
			WindowID string `json:"window_id"`
			Settled  *bool  `json:"settled"`
			During   bool   `json:"during_your_command"`
		} `json:"files"`
		OpenWindows []struct {
			ID string `json:"id"`
		} `json:"open_windows"`
	}
	contractcheck.FailErr(t, "decode overview", json.Unmarshal([]byte(raw), &overview))
	if len(overview.OpenWindows) != 0 {
		t.Fatalf("open windows = %+v, want the program settled", overview.OpenWindows)
	}
	for _, file := range overview.Files {
		if file.Path == "gen.txt" {
			if file.WindowID != out.SourceWindow.ID || file.Settled == nil || !*file.Settled || file.Actor != "external" || !file.During {
				t.Fatalf("generated row = %+v, want an observed change in settled window %s", file, out.SourceWindow.ID)
			}
			return
		}
	}
	t.Fatalf("overview rows = %+v, want gen.txt", overview.Files)
}

// A bisect check is one of the program's external processes, so the window is
// active while it runs.
func TestGitBisectRunHoldsTheWindowWhileItsCheckRuns(t *testing.T) {
	start := time.Now()
	repochangetest.Acquire(t)
	partStart := time.Now()
	f := toolfixture.NewProgramFixture(t)
	programElapsed := time.Since(partStart)
	partStart = time.Now()
	ledger := f.Seed.AttachLedger(t, sourceledger.Timing{})
	ledgerElapsed := time.Since(partStart)
	partStart = time.Now()
	dir := f.Seed.Dir
	gittest.Init(t, dir)
	for _, content := range []string{"one\n", "two\n", "three\n"} {
		contractcheck.FailErr(t, "write tracked file", os.WriteFile(filepath.Join(dir, "a.txt"), []byte(content), 0o644))
		gittest.CommitAll(t, dir, "Change")
	}
	historyElapsed := time.Since(partStart)
	tc := gitProgramContext(dir)
	tc.Identity.Agent = ""
	tc.Source.Commands = ledger.Commands
	done := make(chan error, 1)
	fixtureElapsed := time.Since(start)
	start = time.Now()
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
	untilCheck := time.Since(start)
	start = time.Now()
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
	inWindowElapsed := time.Since(start)
	start = time.Now()
	contractcheck.FailErr(t, "release the check", os.WriteFile(filepath.Join(dir, "release"), nil, 0o644))
	contractcheck.FailErr(t, "run bisect", testutil.Receive(t, "bisect result", done))
	t.Logf("TE05 program fixture=%s ledger attachment=%s repository history=%s", programElapsed, ledgerElapsed, historyElapsed)
	t.Logf("TE05 fixture=%s bisect to check=%s in-window observation=%s release and result=%s", fixtureElapsed, untilCheck, inWindowElapsed, time.Since(start))
}
