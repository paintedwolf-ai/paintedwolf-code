//go:build unix

package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/sandboxmark"
	"github.com/lycaon/lycaon/internal/testutil"
)

// reaperRoleEnv selects which part a re-executed test binary plays.
const reaperRoleEnv = "PW_TEST_REAPER_ROLE"

// startGroup starts a leader in its own process group with one background
// sleep descendant. The leader explicitly retains the reaper role via Wait on
// its child while staying alive until stdin closes or it is killed, and
// ownership-aware cleanup is registered before waiting for the PID file.
func startGroup(t *testing.T) (leader, descendant int) {
	t.Helper()
	self, err := os.Executable()
	testutil.FailErr(t, "locate test binary", err)
	pidFile := filepath.Join(t.TempDir(), "descendant.pid")
	cmd := exec.Command(self, "-test.run=^TestReaperHelperProcess$", "-test.v=false")
	cmd.Env = append(os.Environ(), reaperRoleEnv+"=group-leader:"+pidFile)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	stdin, err := cmd.StdinPipe()
	testutil.FailErr(t, "group leader stdin", err)
	testutil.FailErr(t, "start group leader", cmd.Start())
	leaderInc, ok := osprocess.IncarnationOf(cmd.Process.Pid)
	if !ok {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal("failed to read group leader incarnation")
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	var descendantInc atomic.Pointer[osprocess.Incarnation]
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = osprocess.SignalGroup(leaderInc, syscall.SIGKILL)
		if d := descendantInc.Load(); d != nil {
			_ = osprocess.Signal(*d, syscall.SIGKILL)
		}
		select {
		case <-waited:
		case <-time.After(5 * time.Second):
			t.Errorf("group leader %d did not exit during cleanup", leaderInc.PID)
		}
		if d := descendantInc.Load(); d != nil {
			deadline := time.Now().Add(5 * time.Second)
			for !d.Ended() && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if !d.Ended() {
				t.Errorf("group descendant %d remained alive after cleanup", d.PID)
			}
		}
	})
	descendant = waitForPIDFile(t, pidFile)
	if inc, ok := osprocess.IncarnationOf(descendant); ok {
		descendantInc.Store(&inc)
	}
	return cmd.Process.Pid, descendant
}

func runGroupLeaderHelper(pidFile string) {
	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "start descendant: %v\n", err)
		os.Exit(1)
	}
	childDone := make(chan struct{})
	go func() {
		defer close(childDone)
		_ = child.Wait()
	}()
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(child.Process.Pid)+"\n"), 0o600); err != nil {
		_ = child.Process.Kill()
		<-childDone
		os.Exit(1)
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	_ = child.Process.Kill()
	<-childDone
	os.Exit(0)
}

func reapLines(lines ...string) {
	reap(strings.NewReader(strings.Join(lines, "")))
}

func TestReaperKillsTrackedGroupWhenEngineInputCloses(t *testing.T) {
	leader, descendant := startGroup(t)
	reapLines(fmt.Sprintf("+g%d\n", leader))
	for _, pid := range []int{leader, descendant} {
		waitForProcessGone(t, pid)
	}
}

func TestReaperKillsATrackedSingleProcessOnly(t *testing.T) {
	leader, descendant := startGroup(t)
	reapLines(fmt.Sprintf("+p%d\n", descendant))
	waitForProcessGone(t, descendant)
	if !osprocess.Alive(leader) {
		t.Fatal("reaping one tracked process took its untracked group leader with it")
	}
}

func TestReaperSparesForgottenEntries(t *testing.T) {
	leader, descendant := startGroup(t)
	reapLines(fmt.Sprintf("+g%d\n", leader), fmt.Sprintf("-g%d\n", leader), "garbage\n", "+g-4\n")
	for _, pid := range []int{leader, descendant} {
		if !osprocess.Alive(pid) {
			t.Fatalf("process %d was killed after the engine forgot its group", pid)
		}
	}
}

func TestReaperHoldsAGroupTrackedTwiceUntilBothForgetIt(t *testing.T) {
	leader, _ := startGroup(t)
	reapLines(fmt.Sprintf("+g%d\n", leader), fmt.Sprintf("+g%d\n", leader), fmt.Sprintf("-g%d\n", leader))
	waitForProcessGone(t, leader)
}

func TestReaperKillsSurvivingSessionMembersAfterLeaderExitsAndSparesMismatchedStart(t *testing.T) {
	dir := t.TempDir()
	memberPIDFile := filepath.Join(dir, "member.pid")
	grandchildPIDFile := filepath.Join(dir, "grandchild.pid")

	script := fmt.Sprintf(
		"set -m; sh -c 'echo $$ > %s; sleep 30 & echo $! > %s; wait' & exit 0",
		strconv.Quote(memberPIDFile), strconv.Quote(grandchildPIDFile),
	)
	cmd := exec.Command("sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	testutil.FailErr(t, "start session leader", cmd.Start())
	leaderInc, ok := osprocess.IncarnationOf(cmd.Process.Pid)
	if !ok {
		t.Fatal("failed to read leader incarnation")
	}

	memberPID := waitForPIDFile(t, memberPIDFile)
	grandchildPID := waitForPIDFile(t, grandchildPIDFile)
	t.Cleanup(func() {
		_ = syscall.Kill(memberPID, syscall.SIGKILL)
		_ = syscall.Kill(grandchildPID, syscall.SIGKILL)
	})
	memberInc, ok := osprocess.IncarnationOf(memberPID)
	if !ok {
		t.Fatal("failed to read surviving member incarnation")
	}
	testutil.FailErr(t, "reap exited leader", cmd.Wait())

	bystander := exec.Command("cat")
	stdin, err := bystander.StdinPipe()
	testutil.FailErr(t, "bystander stdin", err)
	defer func() { _ = stdin.Close() }()
	testutil.FailErr(t, "start bystander", bystander.Start())
	defer func() {
		if bystander.ProcessState == nil {
			_ = bystander.Process.Kill()
			_ = bystander.Wait()
		}
	}()
	bystanderInc, ok := osprocess.IncarnationOf(bystander.Process.Pid)
	if !ok {
		t.Fatal("failed to read bystander incarnation")
	}

	// Leader has exited and been forgotten (-g), while memberInc was transferred
	// before leader reap and a stale registration for bystander's PID has a
	// mismatched start timestamp.
	reapLines(
		fmt.Sprintf("+g%d:%d\n", leaderInc.PID, leaderInc.Start),
		fmt.Sprintf("+m%d:%d:%d\n", leaderInc.PID, memberInc.PID, memberInc.Start),
		fmt.Sprintf("-g%d\n", leaderInc.PID),
		fmt.Sprintf("+p%d:%d\n", bystanderInc.PID, bystanderInc.Start-1),
		fmt.Sprintf("+m%d:%d:%d\n", leaderInc.PID, bystanderInc.PID, bystanderInc.Start-1),
	)

	for _, pid := range []int{memberPID, grandchildPID} {
		waitForProcessGone(t, pid)
	}
	if !bystanderInc.Alive() {
		t.Fatal("reaper killed process whose start time differed from its registration")
	}
}

func TestReaperRemovesTrackedDirAfterKillingItsGroup(t *testing.T) {
	leader, descendant := startGroup(t)
	scratch := filepath.Join(t.TempDir(), "scratch")
	testutil.FailErr(t, "create scratch", os.MkdirAll(filepath.Join(scratch, "nested"), 0o700))
	testutil.FailErr(t, "write scratch file", os.WriteFile(filepath.Join(scratch, "nested", "report.json"), []byte("{}"), 0o600))
	reapLines(fmt.Sprintf("+g%d\n", leader), "+d"+scratch+"\n")
	for _, pid := range []int{leader, descendant} {
		waitForProcessGone(t, pid)
	}
	if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tracked directory survived the engine: stat err=%v", err)
	}
}

func TestReaperKillsWhatRunsUnderTheSandboxMarkAndRemovesIt(t *testing.T) {
	leader, descendant := startGroup(t)
	marked, ok := osprocess.IncarnationOf(descendant)
	if !ok {
		t.Fatal("read the marked process incarnation")
	}
	mark := filepath.Join(t.TempDir(), "mark")
	testutil.FailErr(t, "create mark", os.Mkdir(mark, 0o700))
	for _, name := range []string{"own", "foreign"} {
		testutil.FailErr(t, "write marker", os.WriteFile(filepath.Join(mark, name), nil, 0o400))
	}
	var surveyed, drained bool
	ops := defaultReaperOps()
	ops.markedProcesses = func(dir string) ([]osprocess.Incarnation, error) {
		if dir != mark {
			t.Fatalf("unexpected mark %q", dir)
		}
		if !marked.Alive() {
			drained = true
			return nil, nil
		}
		surveyed = true
		return []osprocess.Incarnation{marked}, nil
	}
	reapWithOps(strings.NewReader("+b"+mark+"\n+b"+mark+"\n+brelative/mark\n"), ops)
	waitForProcessGone(t, descendant)
	if !surveyed || !drained {
		t.Fatalf("surveyed marked process %t, observed drain %t", surveyed, drained)
	}
	if !osprocess.Alive(leader) {
		t.Fatal("the sandbox sweep killed a process the mark did not name")
	}
	if _, err := os.Stat(mark); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sandbox mark survived the engine: stat err=%v", err)
	}
}

func TestReaperSparesForgottenAndUnanchoredDirs(t *testing.T) {
	root := t.TempDir()
	forgotten := filepath.Join(root, "forgotten")
	testutil.FailErr(t, "create forgotten dir", os.Mkdir(forgotten, 0o700))
	unclean := filepath.Join(root, "unclean")
	testutil.FailErr(t, "create unclean dir", os.Mkdir(unclean, 0o700))
	reapLines("+d"+forgotten+"\n", "-d"+forgotten+"\n", "+d"+root+"/unclean/.\n", "+drelative\n")
	for _, dir := range []string{forgotten, unclean} {
		if _, err := os.Stat(dir); err != nil {
			testutil.FailErr(t, "reaper removed an untracked directory", err)
		}
	}
}

// A SIGKILLed engine runs no cleanup of its own; only the reaper ends its
// groups and removes its scratch directories.
func TestEngineKilledOutrightTakesItsTrackedGroupsWithIt(t *testing.T) {
	for _, role := range []string{"engine", "engine-group"} {
		t.Run(role, func(t *testing.T) { assertEngineDeathReapsOwnedGroup(t, role) })
	}
}

func assertEngineDeathReapsOwnedGroup(t *testing.T, role string) {
	t.Helper()
	dir := t.TempDir()
	self, err := os.Executable()
	testutil.FailErr(t, "locate test binary", err)
	engine := exec.Command(self, "-test.run=^TestReaperHelperProcess$", "-test.v=false")
	engine.Env = append(os.Environ(), reaperRoleEnv+"="+role+":"+dir)
	engine.Stdout, engine.Stderr = io.Discard, io.Discard
	testutil.FailErr(t, "start engine helper", engine.Start())
	t.Cleanup(func() { _ = engine.Process.Kill(); _ = engine.Wait() })

	leader := waitForPIDFile(t, filepath.Join(dir, "leader.pid"))
	descendant := waitForPIDFile(t, filepath.Join(dir, "descendant.pid"))
	t.Cleanup(func() { _ = syscall.Kill(-leader, syscall.SIGKILL) })
	waitForPIDFile(t, filepath.Join(dir, "tracked.pid"))

	testutil.FailErr(t, "SIGKILL engine helper", engine.Process.Kill())
	_ = engine.Wait()
	for _, pid := range []int{leader, descendant} {
		waitForProcessGone(t, pid)
	}
	scratch := filepath.Join(dir, "scratch")
	for {
		_, err := os.Stat(scratch)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if t.Context().Err() != nil {
			t.Fatalf("tracked directory outlived a SIGKILLed engine: stat err=%v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestReaperHelperProcess plays the engine or its reaper, not a test. It runs
// only when the parent case re-execs this binary with reaperRoleEnv set.
func TestReaperHelperProcess(t *testing.T) {
	role, dir, _ := strings.Cut(os.Getenv(reaperRoleEnv), ":")
	switch role {
	case "engine", "engine-group":
	case "group-leader":
		runGroupLeaderHelper(dir)
		return
	case "action-workspace":
		runActionWorkspaceReaperHelper(dir)
		return
	case "setsid-member":
		runSetsidMemberHelper(dir)
		return
	default:
		t.Skip("helper process for reaper cross-process tests")
	}
	self, err := os.Executable()
	if err == nil {
		err = StartReaper(self, ReaperCommand)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "start reaper: %v\n", err)
		os.Exit(1)
	}
	script := fmt.Sprintf("echo $$ > %s; sleep 30 & echo $! > %s; sleep 30",
		strconv.Quote(filepath.Join(dir, "leader.pid")), strconv.Quote(filepath.Join(dir, "descendant.pid")))
	if role == "engine-group" {
		cmd, cleanup, err := PrepareCommand(context.Background(), "sh", []string{"-c", script}, ExecOpts{Launch: HostLaunch("asynchronous group reaper fixture")})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		group, err := StartInOwnGroup(t.Context(), cmd)
		if err != nil {
			cleanup()
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		go func() { _ = group.Wait(); cleanup() }()
	} else if _, err := StartPipelineAsync(context.Background(), []Stage{{Name: "sh", Args: []string{"-c", script}}}, ExecOpts{Launch: HostLaunch("reaper test"), NoTimeout: true}, nil, nil); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	scratch := filepath.Join(dir, "scratch")
	if err := os.Mkdir(scratch, 0o700); err != nil {
		os.Exit(1)
	}
	TrackScratchDir(scratch)
	if err := os.WriteFile(filepath.Join(dir, "tracked.pid"), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		os.Exit(1)
	}
	time.Sleep(90 * time.Second)
	os.Exit(0)
}

func TestReaperRemovesOnlyTheTrackedActionWorkspace(t *testing.T) {
	state, temp := t.TempDir(), t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", state)
	t.Setenv("TMPDIR", temp)
	active, err := confine.NewActionWorkspace()
	testutil.FailErr(t, "create active action directory", err)
	other, err := confine.NewActionWorkspace()
	testutil.FailErr(t, "create another action directory", err)
	parent := filepath.Dir(active.Path())
	reapLines("+d"+active.Path()+"\n", "+d"+parent+"\n")
	if _, err := os.Stat(active.Path()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tracked action directory survived: %v", err)
	}
	_, err = os.Stat(other.Path())
	testutil.FailErr(t, "untracked action directory must remain", err)
}

func TestEndedWorkIsRemovedAndThisBootsWorkStays(t *testing.T) {
	state := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", state)
	live, err := confine.NewActionWorkspace()
	testutil.FailErr(t, "create action directory", err)
	parent := filepath.Dir(live.Path())
	liveBase := filepath.Base(live.Path())
	wantPrefix := osprocess.TagWithBoot(enginepaths.ActionWorkPrefix)
	liveSuffix, tagged := strings.CutPrefix(liveBase, wantPrefix)
	if !tagged || liveSuffix == "" {
		t.Fatalf("NewActionWorkspace basename %q missing boot-tagged prefix %q", liveBase, wantPrefix)
	}
	currentTag := strings.TrimSuffix(strings.TrimPrefix(wantPrefix, enginepaths.ActionWorkPrefix), "-")
	if _, hasBoot := osprocess.BootID(); hasBoot && (len(currentTag) != 8 || strings.Trim(currentTag, "0123456789abcdef") != "") {
		t.Fatalf("NewActionWorkspace basename %q has non-discoverable boot tag %q", liveBase, currentTag)
	}
	marks := filepath.Join(state, sandboxmark.DirectoryName)
	liveMark := filepath.Join(marks, osprocess.TagWithBoot("")+"42-0011")
	priorBootTag := "00000000"
	if currentTag == priorBootTag {
		priorBootTag = "11111111"
	}
	ended := []string{
		filepath.Join(parent, enginepaths.ActionWorkPrefix+priorBootTag+"-"+liveSuffix),
		filepath.Join(marks, priorBootTag+"-42-0011"),
	}
	kept := []string{
		live.Path(),
		liveMark,
		filepath.Join(parent, enginepaths.ActionWorkPrefix+"unknown-1"),
		filepath.Join(parent, enginepaths.ActionWorkPrefix+"legacy"),
	}
	for _, dir := range append(append([]string(nil), ended...), kept[1:]...) {
		testutil.FailErr(t, "create "+dir, os.MkdirAll(dir, 0o700))
		testutil.FailErr(t, "fill "+dir, os.WriteFile(filepath.Join(dir, "own"), nil, 0o400))
	}
	for _, want := range []int{len(ended), 0} {
		if removed, err := RemoveEndedWork(); err != nil || removed != want {
			t.Fatalf("removed = %d, %v want %d", removed, err, want)
		}
	}
	for _, dir := range ended {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s of an earlier boot remains: %v", dir, err)
		}
	}
	for _, dir := range kept {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("%s must remain: %v", dir, err)
		}
	}
}

func TestReaperDirPathStaysInsideTheTempRoot(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", "/fixture/state")
	root := filepath.Clean(os.TempDir())
	for path, want := range map[string]bool{
		filepath.Join(root, "scan-run"):               true,
		root:                                          false,
		filepath.Dir(root):                            false,
		"/usr/bin":                                    false,
		filepath.Join(root, "..", "else"):             false,
		"relative/scan-run":                           false,
		"/fixture/state/action-work/action-42":        true,
		"/fixture/state/action-work/other":            false,
		"/fixture/state/action-work":                  false,
		"/fixture/state/action-work/action-42/nested": false,
		"/fixture/state/action-work/action-42/..":     false,
		"/fixture/state/action-work/action-42\n":      false,
	} {
		if got := reaperDirPath(path); got != want {
			t.Errorf("reaperDirPath(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestReaperChildEnvKeepsOnlyRootResolutionVars(t *testing.T) {
	t.Setenv("TMPDIR", "/fixture/tmp")
	t.Setenv("HOME", "/fixture/home")
	t.Setenv(configdir.EnvConfigDir, "/fixture/state")
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv("LYCAON_API_TOKEN", "secret-token")
	t.Setenv("PW_UNRELATED_SECRET", "must-not-leak")

	got := map[string]string{}
	for _, entry := range reaperChildEnv() {
		key, val, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", entry)
		}
		got[key] = val
	}
	want := map[string]string{
		"TMPDIR":               "/fixture/tmp",
		"HOME":                 "/fixture/home",
		configdir.EnvConfigDir: "/fixture/state",
		configdir.EnvDev:       "1",
	}
	if len(got) != len(want) {
		t.Fatalf("reaperChildEnv() = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("reaperChildEnv()[%q] = %q, want %q", k, got[k], v)
		}
	}
}

func TestEngineKilledOutrightReapsOwnedActionWorkspaceOnly(t *testing.T) {
	for _, tc := range []struct {
		name         string
		useConfigDir bool
	}{
		{name: "configdir", useConfigDir: true},
		{name: "home-dev", useConfigDir: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			coordDir := t.TempDir()
			tempDir := t.TempDir()
			homeDir := t.TempDir()
			stateDir := t.TempDir()

			self, err := os.Executable()
			testutil.FailErr(t, "locate test binary", err)
			engine := exec.Command(self, "-test.run=^TestReaperHelperProcess$", "-test.v=false")
			engine.Env = []string{
				"TMPDIR=" + tempDir,
				"HOME=" + homeDir,
				configdir.EnvDev + "=1",
				"LYCAON_API_TOKEN=secret-must-not-leak",
				reaperRoleEnv + "=action-workspace:" + coordDir,
			}
			if tc.useConfigDir {
				engine.Env = append(engine.Env, configdir.EnvConfigDir+"="+stateDir)
			}
			engine.Stdout, engine.Stderr = io.Discard, io.Discard
			testutil.FailErr(t, "start engine helper", engine.Start())
			t.Cleanup(func() { _ = engine.Process.Kill(); _ = engine.Wait() })

			waitForPIDFile(t, filepath.Join(coordDir, "ready.pid"))
			raw, err := os.ReadFile(filepath.Join(coordDir, "paths.txt"))
			testutil.FailErr(t, "read workspace paths", err)
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if len(lines) != 4 {
				t.Fatalf("expected 4 paths, got %d: %q", len(lines), string(raw))
			}
			owned, sibling, nonAction, outside := lines[0], lines[1], lines[2], lines[3]

			testutil.FailErr(t, "SIGKILL engine helper", engine.Process.Kill())
			_ = engine.Wait()

			testutil.WaitFor(t, "owned action workspace disappears after SIGKILL", func() bool {
				_, statErr := os.Stat(owned)
				return errors.Is(statErr, os.ErrNotExist)
			})
			for name, path := range map[string]string{
				"untracked sibling action dir":      sibling,
				"non-action dir in action-work":     nonAction,
				"unrelated dir outside action-work": outside,
				"action-work root":                  filepath.Dir(owned),
			} {
				if _, err := os.Stat(path); err != nil {
					t.Fatalf("%s (%s) did not survive SIGKILL: %v", name, path, err)
				}
			}
		})
	}
}

func runActionWorkspaceReaperHelper(coordDir string) {
	self, err := os.Executable()
	if err == nil {
		err = StartReaper(self, ReaperCommand)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "start reaper: %v\n", err)
		os.Exit(1)
	}
	owned, err := confine.NewActionWorkspace()
	if err != nil {
		fmt.Fprintf(os.Stderr, "create owned workspace: %v\n", err)
		os.Exit(1)
	}
	if err := os.WriteFile(filepath.Join(owned.Path(), "report.json"), []byte("{}"), 0o600); err != nil {
		os.Exit(1)
	}
	TrackScratchDir(owned.Path())

	sibling, err := confine.NewActionWorkspace()
	if err != nil {
		fmt.Fprintf(os.Stderr, "create sibling workspace: %v\n", err)
		os.Exit(1)
	}
	actionRoot := filepath.Dir(owned.Path())
	nonAction := filepath.Join(actionRoot, "keep-me")
	if err := os.MkdirAll(nonAction, 0o700); err != nil {
		os.Exit(1)
	}
	outside := filepath.Join(filepath.Dir(actionRoot), "unrelated")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		os.Exit(1)
	}

	// Directly send out-of-scope directory entries over the pipe to prove the
	// reaper child itself enforces narrow deletion authority after SIGKILL.
	for _, rejected := range []string{
		actionRoot,
		nonAction,
		outside,
		owned.Path() + "/..",
		filepath.Join(owned.Path(), "nested"),
	} {
		_ = sendReaper('+', reaperDir, rejected)
	}

	payload := strings.Join([]string{owned.Path(), sibling.Path(), nonAction, outside}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(coordDir, "paths.txt"), []byte(payload), 0o600); err != nil {
		os.Exit(1)
	}
	if err := os.WriteFile(filepath.Join(coordDir, "ready.pid"), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		os.Exit(1)
	}
	time.Sleep(90 * time.Second)
	os.Exit(0)
}

func TestEnsureReaperStartsAndReplacesCompanion(t *testing.T) {
	self, err := os.Executable()
	testutil.FailErr(t, "locate test binary", err)
	t.Cleanup(func() {
		reaper.mu.Lock()
		defer reaper.mu.Unlock()
		if reaper.pipe != nil {
			_ = reaper.pipe.Close()
			if reaper.cmd != nil {
				_ = reaper.cmd.Wait()
			}
			reaper.pipe = nil
			reaper.cmd = nil
		}
	})
	testutil.FailErr(t, "ensure reaper", ensureReaper())
	testutil.FailErr(t, "ensure reaper idempotent", ensureReaper())
	testutil.FailErr(t, "replace reaper", StartReaper(self, ReaperCommand))
	if err := StartReaper("/nonexistent/reaper"); err == nil {
		t.Fatal("StartReaper with missing binary succeeded")
	}
	reaper.mu.Lock()
	if reaper.pipe != nil {
		_ = reaper.pipe.Close()
	}
	reaper.mu.Unlock()
	if sendReaper('+', reaperGroup, "1") {
		t.Fatal("sendReaper succeeded on closed pipe")
	}
}

// Each launched child counts once, whether it registers as a process or a group.
func TestProcessLaunchesCountEachRegisteredChild(t *testing.T) {
	leader, _ := startGroup(t)
	single := exec.Command("sleep", "30")
	testutil.FailErr(t, "start single process", single.Start())
	t.Cleanup(func() { _ = single.Process.Kill(); _ = single.Wait() })
	before := processLaunches.Count("launches")
	TrackProcess(single.Process.Pid)()
	inc, ok := osprocess.IncarnationOf(leader)
	if !ok {
		t.Fatal("group leader has no incarnation")
	}
	trackIncarnation(reaperGroup, inc)()
	// A child that exited before its start time was read still counts.
	TrackProcess(1 << 30)()
	if got := processLaunches.Count("launches") - before; got != 3 {
		t.Fatalf("three registered children counted %d launches", got)
	}
}

// A guarded launch counts once under its program's base name.
func TestGuardedLaunchCountsItsProgram(t *testing.T) {
	guard, err := newRunGuard(ProcessPriorityNormal)
	testutil.FailErr(t, "newRunGuard", err)
	defer guard.release()
	cmd := exec.CommandContext(t.Context(), "true")
	before := programLaunches.Count("true")
	guard.configure(cmd)
	testutil.FailErr(t, "start true", cmd.Start())
	testutil.FailErr(t, "guard onStarted", guard.onStarted(cmd))
	_ = guard.wait(cmd)
	if got := programLaunches.Count("true") - before; got != 1 {
		t.Fatalf("one launch of true counted %d", got)
	}
}

func runSetsidMemberHelper(dir string) {
	signal.Ignore(syscall.SIGTERM)
	if err := os.WriteFile(filepath.Join(dir, "ready.pid"), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		os.Exit(1)
	}
	goFile := filepath.Join(dir, "go")
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(goFile); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	sid, err := syscall.Setsid()
	if err != nil {
		fmt.Fprintf(os.Stderr, "setsid: %v\n", err)
		os.Exit(1)
	}
	if err := os.WriteFile(filepath.Join(dir, "detached.pid"), []byte(strconv.Itoa(sid)+"\n"), 0o600); err != nil {
		os.Exit(1)
	}
	time.Sleep(60 * time.Second)
	os.Exit(0)
}

func startSessionWithSetsidMember(t *testing.T) (*exec.Cmd, string) {
	t.Helper()
	self, err := os.Executable()
	testutil.FailErr(t, "locate test binary", err)
	memberDir := t.TempDir()
	// exec keeps the sleep in the leader itself, so killing the leader alone
	// leaves no unregistered member of its session behind.
	script := fmt.Sprintf("%s -test.run=^TestReaperHelperProcess$ -test.v=false & exec sleep 60", strconv.Quote(self))
	cmd := exec.CommandContext(t.Context(), "sh", "-c", script)
	cmd.Env = append(os.Environ(), reaperRoleEnv+"=setsid-member:"+memberDir)
	return cmd, memberDir
}

func triggerSetsid(t *testing.T, memberDir string, memberPID int) {
	t.Helper()
	testutil.FailErr(t, "signal member to call setsid", os.WriteFile(filepath.Join(memberDir, "go"), []byte("1"), 0o600))
	newSID := waitForPIDFile(t, filepath.Join(memberDir, "detached.pid"))
	if newSID != memberPID {
		t.Fatalf("setsid returned sid %d, want %d", newSID, memberPID)
	}
}

func TestKnownMemberCallingSetsidEndsThroughGuardAndCompanion(t *testing.T) {
	startBystander := func(t *testing.T) osprocess.Incarnation {
		t.Helper()
		bystander := exec.Command("sleep", "60")
		testutil.FailErr(t, "start bystander", bystander.Start())
		t.Cleanup(func() {
			if bystander.ProcessState == nil {
				_ = bystander.Process.Kill()
				_ = bystander.Wait()
			}
		})
		inc, ok := osprocess.IncarnationOf(bystander.Process.Pid)
		if !ok {
			t.Fatal("failed to read bystander incarnation")
		}
		return inc
	}

	t.Run("guard", func(t *testing.T) {
		cmd, memberDir := startSessionWithSetsidMember(t)
		guard, err := newRunGuard(ProcessPriorityNormal)
		testutil.FailErr(t, "newRunGuard", err)
		ug := guard.(*unixGuard)
		ug.configure(cmd)
		testutil.FailErr(t, "start guarded leader", cmd.Start())
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
		testutil.FailErr(t, "guard onStarted", ug.onStarted(cmd))

		memberPID := waitForPIDFile(t, filepath.Join(memberDir, "ready.pid"))
		memberInc, ok := osprocess.IncarnationOf(memberPID)
		if !ok {
			t.Fatal("failed to read member incarnation")
		}
		t.Cleanup(func() { _ = osprocess.Signal(memberInc, syscall.SIGKILL) })

		// List session members before the child calls setsid.
		ug.snapshotBeforeReap()
		triggerSetsid(t, memberDir, memberPID)

		bystander := startBystander(t)
		ug.mu.Lock()
		ug.snapshot = appendIncarnation(ug.snapshot, osprocess.Incarnation{PID: bystander.PID, Start: bystander.Start - 1})
		ug.mu.Unlock()

		ug.terminate(cmd)
		_ = ug.wait(cmd)
		ug.kill(cmd)
		ug.release()

		if ug.unresolved {
			t.Fatal("guard left session unresolved after known member called setsid")
		}
		testutil.WaitFor(t, "detached member ended", memberInc.Ended)
		if memberInc.Alive() {
			t.Fatal("known member that called setsid survived guard cleanup")
		}
		if !bystander.Alive() {
			t.Fatal("guard signalled bystander whose start time differed")
		}
	})

	t.Run("companion", func(t *testing.T) {
		cmd, memberDir := startSessionWithSetsidMember(t)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		testutil.FailErr(t, "start session leader", cmd.Start())
		leaderInc, ok := osprocess.IncarnationOf(cmd.Process.Pid)
		if !ok {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatal("failed to read leader incarnation")
		}

		memberPID := waitForPIDFile(t, filepath.Join(memberDir, "ready.pid"))
		memberInc, ok := osprocess.IncarnationOf(memberPID)
		if !ok {
			t.Fatal("failed to read member incarnation")
		}
		t.Cleanup(func() { _ = osprocess.Signal(memberInc, syscall.SIGKILL) })

		triggerSetsid(t, memberDir, memberPID)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()

		bystander := startBystander(t)
		scratch := filepath.Join(t.TempDir(), "scratch")
		testutil.FailErr(t, "create scratch", os.Mkdir(scratch, 0o700))

		var dirMissingWhileAlive atomic.Bool
		ops := defaultReaperOps()
		baseAlive := ops.incarnationAlive
		ops.incarnationAlive = func(inc osprocess.Incarnation) bool {
			alive := baseAlive(inc)
			if inc == memberInc && alive {
				if _, err := os.Stat(scratch); err != nil {
					dirMissingWhileAlive.Store(true)
				}
			}
			return alive
		}

		input := strings.Join([]string{
			fmt.Sprintf("+g%d:%d\n", leaderInc.PID, leaderInc.Start),
			fmt.Sprintf("+m%d:%d:%d\n", leaderInc.PID, memberInc.PID, memberInc.Start),
			fmt.Sprintf("+m%d:%d:%d\n", leaderInc.PID, bystander.PID, bystander.Start-1),
			fmt.Sprintf("-g%d\n", leaderInc.PID),
			"+d" + scratch + "\n",
		}, "")
		reapWithOps(strings.NewReader(input), ops)

		if memberInc.Alive() {
			t.Fatal("known member that called setsid survived companion reap")
		}
		if dirMissingWhileAlive.Load() {
			t.Fatal("companion removed tracked directory while killed member was still alive")
		}
		if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("tracked directory survived companion reap: %v", err)
		}
		if !bystander.Alive() {
			t.Fatal("companion signalled bystander whose start time differed")
		}
	})
}
