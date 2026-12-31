package lineage_test

import (
	"os"
	"os/exec"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/testutil"
)

// sleeper starts a detached descendant holding the lineage descriptor.
func sleeper(t *testing.T, l *lineage.Lineage, setsid bool) *exec.Cmd {
	t.Helper()
	// sleep itself holds the inherited descriptor, so the cleanup's kill ends it.
	cmd := exec.Command("/bin/sleep", "30")
	cmd.ExtraFiles = []*os.File{l.ChildFile()}
	if setsid {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start descendant: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd
}

func TestLineageObservesDescendants(t *testing.T) {
	testutil.RequireLineage(t, lineage.Supported())
	l, err := lineage.Open("test", "")
	if err != nil {
		t.Fatalf("open lineage: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })

	cmd := sleeper(t, l, false)
	l.Started()

	if !l.Live() {
		t.Fatal("lineage reports no descendants while one runs")
	}
	members, err := l.Survivors()
	if err != nil {
		t.Fatalf("survivors: %v", err)
	}
	if !slices.Contains(members, cmd.Process.Pid) {
		t.Fatalf("members %v omit the started descendant %d", members, cmd.Process.Pid)
	}
	owner, ok := lineage.Of(cmd.Process.Pid)
	if !ok || owner.ID() != l.ID() {
		t.Fatalf("Of(%d) did not resolve the owning lineage", cmd.Process.Pid)
	}
}

// A descendant that leaves the process group is still attributable.
func TestLineageSurvivesSetsid(t *testing.T) {
	testutil.RequireLineage(t, lineage.Supported())
	l, err := lineage.Open("test", "")
	if err != nil {
		t.Fatalf("open lineage: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })

	cmd := sleeper(t, l, true)
	l.Started()

	survivors, err := l.Survivors()
	if err != nil {
		t.Fatalf("survivors: %v", err)
	}
	if !slices.Contains(survivors, cmd.Process.Pid) {
		t.Fatalf("survivors %v omit the detached descendant %d", survivors, cmd.Process.Pid)
	}
}

func TestLineageEndsWithItsDescendants(t *testing.T) {
	testutil.RequireLineage(t, lineage.Supported())
	l, err := lineage.Open("test", "")
	if err != nil {
		t.Fatalf("open lineage: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })

	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	cmd.ExtraFiles = []*os.File{l.ChildFile()}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	l.Started()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait: %v", err)
	}
	for l.Live() && t.Context().Err() == nil {
		time.Sleep(10 * time.Millisecond)
	}
	if l.Live() {
		t.Fatal("lineage still reports descendants after the only one exited")
	}
}

// A survivor stays nameable after its action ends, so a later refusal can say
// which action left it behind, and a server it runs still belongs to its session.
func TestRetiredLineageStillNamesItsSurvivors(t *testing.T) {
	testutil.RequireLineage(t, lineage.Supported())
	l, err := lineage.Open("command:call_1", "session-1")
	if err != nil {
		t.Fatalf("open lineage: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	cmd := sleeper(t, l, true)
	l.Started()
	if _, ok := lineage.Of(cmd.Process.Pid); !ok {
		t.Fatal("descendant not attributed while the action runs")
	}

	l.Retire()

	found, ok := lineage.Of(cmd.Process.Pid)
	if !ok {
		t.Fatal("retired lineage no longer names its surviving descendant")
	}
	if found.State() != lineage.StateRetired {
		t.Fatalf("survivor resolved to state %q, want retired", found.State())
	}
	if found.Owner() != "command:call_1" {
		t.Fatalf("survivor resolved to owner %q, want the action that started it", found.Owner())
	}
	if found.Session() != "session-1" {
		t.Fatalf("survivor resolved to session %q, want the session whose action started it", found.Session())
	}
}

func TestReleasedLineageResolvesNothing(t *testing.T) {
	testutil.RequireLineage(t, lineage.Supported())
	l, err := lineage.Open("test", "")
	if err != nil {
		t.Fatalf("open lineage: %v", err)
	}
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	cmd.ExtraFiles = []*os.File{l.ChildFile()}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	pid := cmd.Process.Pid
	l.Started()
	_ = cmd.Wait()
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, ok := lineage.Of(pid); ok {
		t.Fatal("released lineage still attributes a pid")
	}
}

// A retired lineage gives back its descriptor once its last descendant exits,
// rather than waiting to be evicted.
func TestRetiredLineageIsReclaimedWhenItsSurvivorsExit(t *testing.T) {
	testutil.RequireLineage(t, lineage.Supported())
	l, err := lineage.Open("command:call_1", "")
	if err != nil {
		t.Fatalf("open lineage: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	cmd := sleeper(t, l, true)
	l.Started()
	if _, err := l.Survivors(); err != nil {
		t.Fatalf("survivors: %v", err)
	}
	pid := cmd.Process.Pid
	l.Retire()
	if _, ok := lineage.Of(pid); !ok {
		t.Fatal("retired lineage stopped naming its survivor too early")
	}

	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait()
	testutil.WaitFor(t, "the retired lineage releases its descriptor", func() bool {
		_, ok := lineage.Of(pid)
		return !ok
	})
}

// A session's members are the descendants of every launch it made, including
// one that finished and left a process running, and nobody else's.
func TestSessionLaunchesNameOnlyTheSessionsDescendants(t *testing.T) {
	mine, err := lineage.Open("command:call_1", "session-members")
	if err != nil {
		t.Fatalf("open lineage: %v", err)
	}
	t.Cleanup(func() { _ = mine.Close() })
	theirs, err := lineage.Open("command:call_2", "session-other")
	if err != nil {
		t.Fatalf("open lineage: %v", err)
	}
	t.Cleanup(func() { _ = theirs.Close() })
	own := sleeper(t, mine, true)
	mine.Started()
	other := sleeper(t, theirs, false)
	theirs.Started()
	mine.Retire()

	members, err := lineage.SessionLaunches("session-members")
	if err != nil {
		t.Fatalf("session members: %v", err)
	}
	if _, ok := members[own.Process.Pid]; !ok {
		t.Fatalf("retired launch's survivor %d missing from %v", own.Process.Pid, members)
	}
	if _, ok := members[other.Process.Pid]; ok {
		t.Fatalf("another session's descendant %d listed as a member", other.Process.Pid)
	}
	if _, ok := members[os.Getpid()]; ok {
		t.Fatal("the engine itself listed as a session member")
	}
	if none, err := lineage.SessionLaunches(""); err != nil || len(none) != 0 {
		t.Fatalf("an unnamed session owns %v (%v)", none, err)
	}
}

func TestLineageSpawnFileSupportsMultipleLaunchesUntilRetire(t *testing.T) {
	testutil.RequireLineage(t, lineage.Supported())
	l, err := lineage.Open("command:multi", "session-multi")
	testutil.FailErr(t, "open lineage", err)
	t.Cleanup(func() { _ = l.Close() })

	m1, err := l.SpawnFile()
	testutil.FailErr(t, "first spawn file", err)
	first := exec.Command("/bin/sh", "-c", "exit 0")
	first.ExtraFiles = []*os.File{m1}
	testutil.FailErr(t, "run first child", first.Run())
	_ = m1.Close()

	m2, err := l.SpawnFile()
	testutil.FailErr(t, "second spawn file", err)
	if m2 == nil {
		t.Fatal("second spawn file returned nil while lineage is live")
	}
	second := exec.Command("/bin/sleep", "30")
	second.ExtraFiles = []*os.File{m2}
	testutil.FailErr(t, "start second child", second.Start())
	_ = m2.Close()
	t.Cleanup(func() {
		_ = second.Process.Kill()
		_ = second.Wait()
	})

	if owner, ok := lineage.Of(second.Process.Pid); !ok || owner.ID() != l.ID() {
		t.Fatalf("Of(%d) = (%v, %v), want live lineage %s", second.Process.Pid, owner, ok, l.ID())
	}

	l.Retire()
	if m3, err := l.SpawnFile(); err != nil || m3 != nil {
		t.Fatalf("SpawnFile after Retire = (%v, %v), want (nil, nil)", m3, err)
	}
	if !l.Live() {
		t.Fatal("retired lineage reports dead while second child still runs")
	}
	_ = second.Process.Kill()
	_ = second.Wait()
	for l.Live() && t.Context().Err() == nil {
		time.Sleep(10 * time.Millisecond)
	}
	if l.Live() {
		t.Fatal("retired lineage still live after last child exited")
	}
}
