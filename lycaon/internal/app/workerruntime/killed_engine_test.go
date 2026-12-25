//go:build darwin || linux

package workerruntime

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/mounttest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	killedEngineDir     = "LYCAON_TEST_KILLED_ENGINE_DIR"
	killedEngineEarlier = "LYCAON_TEST_KILLED_ENGINE_EARLIER_ROUND"
	leftRoundPrefix     = "left round: "
)

// leftRound is what the test needs to know of the round a killed engine left open.
type leftRound struct {
	Project, WorkerID, Folder, ClaimToken string
}

// The system's mount is served by the engine's process and dies with it. The next engine settles
// that mount, gives the round its folder with the newest file, and the round finishes.
func TestAnOpenRoundGoesOnAfterItsEngineIsKilled(t *testing.T) {
	kind := roundKind{lane: true, mounted: true, system: true}
	mounttest.Require(t, kind.selector(nil))
	if dir := os.Getenv(killedEngineDir); dir != "" {
		leaveOpenRound(t, dir, kind)
		return
	}
	for _, earlier := range []bool{false, true} {
		t.Run("after an earlier round "+strconv.FormatBool(earlier), func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			testutil.FailErr(t, "resolve folder", err)
			state := filepath.Join(dir, "state")
			testutil.FailErr(t, "create state folder", os.Mkdir(state, 0o700))
			left := killEngineWithOpenRound(t, dir, state, earlier)
			t.Setenv("LYCAON_CONFIG_DIR", state)

			h := &roundHost{
				engineFixture: &engineFixture{
					t: t, database: testdbfixture.OpenPath(t, filepath.Join(state, "store.db")), project: left.Project,
					stateRoot: state, dataRoot: state, recoveries: platform.ConnectionRecoveries(),
				},
				kind: kind, workerID: left.WorkerID,
				coord: workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"},
			}
			t.Cleanup(func() {
				if h.engine != nil {
					_ = h.engine.Workspace.DestroyWorkerWorkspace(context.WithoutCancel(t.Context()), &workspace.Binding{ID: workspace.BranchName(left.Folder), Root: left.Folder})
				}
				if mounted, err := adapter.MountBoundaryPresent(left.Folder); mounted || err != nil {
					t.Errorf("a mount stays at %s: %v", left.Folder, err)
				}
			})
			h.startAgain()

			if after, ok := h.engine.Queue.Get("job-2"); !ok || after.Status != api.WorkerStatusRunning {
				t.Fatalf("after the restart the round is %+v", after)
			}
			again := h.open("job-2")
			if again.WorkspaceRoot != left.Folder {
				t.Fatalf("the round moved from %s to %s", left.Folder, again.WorkspaceRoot)
			}
			again.ClaimToken = left.ClaimToken
			h.requireFile(again, notesPath, "unfinished\n")
			if earlier {
				h.requireFile(again, primaryPath, "first round\n")
			}
			if got := h.finish(again, notesPath); got != "unfinished\n" {
				t.Fatalf("the result holds %q", got)
			}
		})
	}
}

// leaveOpenRound is the engine that gets killed: it opens a round, reports it and stays.
func leaveOpenRound(t *testing.T, state string, kind roundKind) {
	t.Helper()
	fixture := newEngineFixtureOn(t, testdbfixture.OpenPath(t, filepath.Join(state, "store.db")))
	fixture.recoveries = platform.ConnectionRecoveries()
	h := newRoundHostOver(t, fixture, kind)
	if os.Getenv(killedEngineEarlier) == "true" {
		first := h.start("job-1")
		h.write(first, primaryPath, "first round\n")
		h.finish(first, primaryPath)
	}
	round := h.start("job-2")
	h.write(round, notesPath, "unfinished\n")
	if mounted, err := adapter.MountBoundaryPresent(round.WorkspaceRoot); err != nil || !mounted {
		t.Fatalf("the round's folder is not a mount: mounted=%v err=%v", mounted, err)
	}
	raw, err := json.Marshal(leftRound{Project: h.project, WorkerID: h.workerID, Folder: round.WorkspaceRoot, ClaimToken: round.ClaimToken})
	testutil.FailErr(t, "encode round", err)
	_, err = os.Stdout.WriteString(leftRoundPrefix + string(raw) + "\n")
	testutil.FailErr(t, "report round", err)
	// The end of the parent's pipe also ends an engine whose parent died before killing it.
	_, _ = bufio.NewReader(os.Stdin).ReadByte()
}

// killEngineWithOpenRound runs an engine in its own process until its round is open, and kills it.
func killEngineWithOpenRound(t *testing.T, dir, state string, earlier bool) leftRound {
	t.Helper()
	engine := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAnOpenRoundGoesOnAfterItsEngineIsKilled$")
	engine.Env = append(os.Environ(), "TMPDIR="+dir, "LYCAON_CONFIG_DIR="+state, killedEngineDir+"="+state, killedEngineEarlier+"="+strconv.FormatBool(earlier))
	engine.Stderr = os.Stderr
	input, err := engine.StdinPipe()
	testutil.FailErr(t, "open engine input", err)
	defer func() { _ = input.Close() }()
	output, err := engine.StdoutPipe()
	testutil.FailErr(t, "open engine output", err)
	testutil.FailErr(t, "start engine", engine.Start())

	var left leftRound
	var said strings.Builder
	lines := bufio.NewScanner(output)
	for left.Folder == "" && lines.Scan() {
		if raw, ok := strings.CutPrefix(lines.Text(), leftRoundPrefix); ok {
			testutil.FailErr(t, "decode round", json.Unmarshal([]byte(raw), &left))
			break
		}
		said.WriteString(lines.Text() + "\n")
	}
	_ = engine.Process.Kill()
	_ = engine.Wait()
	if left.Folder == "" {
		t.Fatalf("the engine opened no round:\n%s", said.String())
	}
	return left
}
