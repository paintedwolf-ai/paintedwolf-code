package bgprocess_test

import (
	"context"
	"errors"
	"net/netip"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestProjectBackgroundIndexingAndSessionCounts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sleep/true fixtures are unix-oriented")
	}
	var (
		mu     sync.Mutex
		events []api.ProjectBackgroundEvent
	)
	reg := newTestRegistry(t, bgprocess.Config{
		MaxBackground: 4,
		MaxAwaited:    4,
		MaxRecent:     2,
	}, bgprocess.Hooks{
		PublishProject: func(_ context.Context, ev api.ProjectBackgroundEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		},
	})
	t.Cleanup(func() { _ = reg.Lifecycle.Close(context.Background()) })
	runner := hostcmd.NewRunner()
	dir1 := t.TempDir()
	dir2 := t.TempDir()

	// Start a running background command in proj-1 from a worker child session.
	bg1, err := reg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
		SessionID:     "worker-child-1",
		RootSessionID: "chat-root-1",
		ProjectID:     "proj-1",
		Runner:        runner,
		Mode:          bgprocess.JobModeBackground,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("proj-1 bg"),
			ProjectDir: dir1,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"30"}}},
		},
	})
	testutil.FailErr(t, "start bg1", err)

	// Start an unpromoted inline awaited command in proj-1 (must be excluded).
	awaitedUnpromoted, err := reg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
		SessionID:       "chat-root-1",
		ProjectID:       "proj-1",
		Runner:          runner,
		Mode:            bgprocess.JobModeAwaited,
		AllowConcurrent: true,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("proj-1 inline awaited"),
			ProjectDir: dir1,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"29"}}},
		},
	})
	testutil.FailErr(t, "start awaitedUnpromoted", err)

	// Start an awaited command in proj-1 and promote it to background.
	promoted1, err := reg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
		SessionID:       "chat-root-2",
		ProjectID:       "proj-1",
		Runner:          runner,
		Mode:            bgprocess.JobModeAwaited,
		AllowConcurrent: true,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("proj-1 promoted"),
			ProjectDir: dir1,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"28"}}},
		},
	})
	testutil.FailErr(t, "start promoted1", err)
	testutil.FailErr(t, "promote promoted1", reg.Output.Promote(t.Context(), "chat-root-2", promoted1))

	// Start a running background command in proj-2.
	bg2, err := reg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
		SessionID: "chat-proj-2",
		ProjectID: "proj-2",
		Runner:    runner,
		Mode:      bgprocess.JobModeBackground,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("proj-2 bg"),
			ProjectDir: dir2,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"27"}}},
		},
	})
	testutil.FailErr(t, "start bg2", err)

	list1, rev1 := reg.ListProjectBackground(t.Context(), "proj-1")
	if rev1 < 2 {
		t.Fatalf("proj-1 revision = %d, want >= 2", rev1)
	}
	if len(list1) != 2 {
		t.Fatalf("proj-1 background list = %+v, want 2 items (bg1 and promoted1, excluding %s)", list1, awaitedUnpromoted)
	}
	seenHandles := map[string]bgprocess.ProjectProcess{}
	for _, item := range list1 {
		seenHandles[item.Handle] = item
	}
	if _, ok := seenHandles[awaitedUnpromoted]; ok {
		t.Fatalf("unpromoted awaited command %s leaked into project background list", awaitedUnpromoted)
	}
	if _, ok := seenHandles[bg2]; ok {
		t.Fatalf("other project command %s leaked into proj-1 list", bg2)
	}
	if got := seenHandles[bg1].RootSessionID; got != "chat-root-1" {
		t.Fatalf("worker child command RootSessionID = %q, want chat-root-1", got)
	}

	counts1 := reg.SessionBackgroundRunningCounts("proj-1")
	if counts1["chat-root-1"] != 1 || counts1["chat-root-2"] != 1 {
		t.Fatalf("SessionBackgroundRunningCounts(proj-1) = %+v, want chat-root-1=1, chat-root-2=1", counts1)
	}
	if got := reg.SessionBackgroundRunningCount("chat-root-1"); got != 1 {
		t.Fatalf("SessionBackgroundRunningCount(chat-root-1) = %d, want 1", got)
	}

	allRunning := reg.AllRunningBackgroundProcesses(t.Context())
	if len(allRunning) != 3 {
		t.Fatalf("AllRunningBackgroundProcesses = %+v, want 3 running jobs across proj-1 and proj-2", allRunning)
	}

	// Complete 3 quick background commands in proj-1 to verify MaxRecent=2 pruning.
	for i := range 3 {
		h, err := reg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
			SessionID: "chat-recent",
			ProjectID: "proj-1",
			Runner:    runner,
			Mode:      bgprocess.JobModeBackground,
			Request: hostcmd.Request{
				Launch:     exec.HostLaunch("proj-1 quick"),
				ProjectDir: dir1,
				IOParams:   hostcmd.IOParams{InlineEnv: map[string]string{"ITER": strconv.Itoa(i)}},
				Stages:     []exec.Stage{{Name: "true"}},
			},
		})
		testutil.FailErr(t, "start quick command", err)
		finished, err := reg.Lifecycle.Await(t.Context(), "chat-recent", h, 5*time.Second)
		testutil.FailErr(t, "await quick command", err)
		if !finished {
			t.Fatal("quick command did not finish")
		}
	}

	listAfterRecent, _ := reg.ListProjectBackground(t.Context(), "proj-1")
	endedCount := 0
	runningCount := 0
	for _, item := range listAfterRecent {
		if item.Running {
			runningCount++
		} else {
			endedCount++
		}
	}
	if runningCount != 2 || endedCount != 2 {
		t.Fatalf("after 3 completed jobs with MaxRecent=2: running=%d ended=%d, want running=2 ended=2", runningCount, endedCount)
	}

	mu.Lock()
	gotEvents := append([]api.ProjectBackgroundEvent(nil), events...)
	mu.Unlock()
	var prevRev int64
	for _, ev := range gotEvents {
		if ev.ProjectID == "proj-1" {
			if ev.Revision <= prevRev {
				t.Fatalf("proj-1 event revision %d not strictly increasing after %d", ev.Revision, prevRev)
			}
			prevRev = ev.Revision
		}
	}
}

func TestListenerSweepSharedScanCoalescingAndPortChangeEvents(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh/sleep fixture is unix-oriented")
	}
	var (
		scanCount atomic.Int32
		portMu    sync.Mutex
		mockPorts = map[string][]netip.AddrPort{}
		eventMu   sync.Mutex
		events    []api.ProjectBackgroundEvent
		portCh    = make(chan api.ProjectBackgroundEvent, 16)
	)

	reg := newTestRegistry(t, bgprocess.Config{
		MaxBackground:        4,
		SweepInterval:        150 * time.Millisecond,
		OutputCoalesceWindow: 40 * time.Millisecond,
		ListenerObserver: func(_ context.Context) ([]bgprocess.ObservedListener, error) {
			scanCount.Add(1)
			portMu.Lock()
			defer portMu.Unlock()
			var out []bgprocess.ObservedListener
			for handle, addrs := range mockPorts {
				for _, addr := range addrs {
					out = append(out, bgprocess.ObservedListener{
						Addr:   addr,
						Handle: handle,
					})
				}
			}
			return out, nil
		},
	}, bgprocess.Hooks{
		PublishProject: func(_ context.Context, ev api.ProjectBackgroundEvent) {
			eventMu.Lock()
			events = append(events, ev)
			eventMu.Unlock()
			if ev.Action == "ports_changed" {
				select {
				case portCh <- ev:
				default:
				}
			}
		},
	})
	t.Cleanup(func() { _ = reg.Lifecycle.Close(context.Background()) })
	runner := hostcmd.NewRunner()
	dir := t.TempDir()

	h1, err := reg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
		SessionID: "sess-1", ProjectID: "proj-1", Runner: runner, Mode: bgprocess.JobModeBackground,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("server 1"),
			ProjectDir: dir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"30"}}},
		},
	})
	testutil.FailErr(t, "start h1", err)

	h2, err := reg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
		SessionID: "sess-1", ProjectID: "proj-1", Runner: runner, Mode: bgprocess.JobModeBackground,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("server 2"),
			ProjectDir: dir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"29"}}},
		},
	})
	testutil.FailErr(t, "start h2", err)

	// Configure multi-family listening endpoints on h1 and trigger a refresh.
	portMu.Lock()
	mockPorts[h1] = []netip.AddrPort{
		netip.MustParseAddrPort("127.0.0.1:8080"),
		netip.MustParseAddrPort("[::1]:8080"),
	}
	portMu.Unlock()

	reg.RefreshListeners(t.Context())

	select {
	case ev := <-portCh:
		if ev.ProcessID != h1 || ev.Action != "ports_changed" {
			t.Fatalf("unexpected port event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ports_changed event")
	}

	rows, _ := reg.ListProjectBackground(t.Context(), "proj-1")
	var h1Row *bgprocess.ProjectProcess
	for i := range rows {
		if rows[i].Handle == h1 {
			h1Row = &rows[i]
			break
		}
	}
	if h1Row == nil || !slices.Equal(h1Row.Ports, []string{"127.0.0.1:8080", "[::1]:8080"}) {
		t.Fatalf("h1 ports = %+v, want [127.0.0.1:8080 [::1]:8080]", h1Row)
	}

	// A second refresh with identical ports must NOT emit another ports_changed event.
	reg.RefreshListeners(t.Context())
	select {
	case ev := <-portCh:
		t.Fatalf("duplicate ports_changed event emitted when ports did not change: %+v", ev)
	default:
	}

	// Stop both background jobs and verify periodic sweeps stop once no live jobs remain.
	_, err = reg.Lifecycle.StopProjectProcess("proj-1", h1, bgprocess.TerminationStoppedByUser)
	testutil.FailErr(t, "stop h1", err)
	_, err = reg.Lifecycle.StopProjectProcess("proj-1", h2, bgprocess.TerminationStoppedByUser)
	testutil.FailErr(t, "stop h2", err)

	for _, h := range []string{h1, h2} {
		finished, waitErr := reg.Lifecycle.Await(t.Context(), "sess-1", h, 5*time.Second)
		testutil.FailErr(t, "await "+h, waitErr)
		if !finished {
			t.Fatalf("handle %s did not settle after stop", h)
		}
	}

	// The last job's end stops the sweep loop before its completion is visible.
	if reg.Lifecycle.ListenerSweepRunning() {
		t.Fatal("sweeper kept running after all background jobs ended")
	}
}

func TestRootDetachAdmissionBoundaryBlocksConcurrentLaunchAndPromotion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sleep fixture is unix-oriented")
	}
	reg := newTestRegistry(t, bgprocess.Config{MaxBackground: 8, MaxAwaited: 8}, bgprocess.Hooks{})
	t.Cleanup(func() { _ = reg.Lifecycle.Close(context.Background()) })
	runner := hostcmd.NewRunner()
	rootA := t.TempDir()

	// Both jobs ignore SIGTERM, so they still run while StopUnderRoot waits for
	// them: a concurrent launch and promotion meet the detach.
	ready := func(handle string) {
		t.Helper()
		testutil.WaitFor(t, handle+" installs its SIGTERM trap", func() bool {
			snap, readErr := reg.Output.ReadRawOutput("sess-1", handle, 0)
			if readErr != nil {
				return false
			}
			return slices.ContainsFunc(snap.Output.Chunks, func(c bgprocess.OutputChunk) bool { return strings.Contains(c.Text, "ready") })
		})
	}
	bgHandle, err := reg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
		SessionID: "sess-1", ProjectID: "proj-1", Runner: runner, Mode: bgprocess.JobModeBackground,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("bg under rootA"),
			ProjectDir: rootA,
			Stages:     []exec.Stage{{Name: "sh", Args: []string{"-c", "trap '' TERM; printf ready; sleep 30"}}},
		},
	})
	testutil.FailErr(t, "start bgHandle", err)
	ready(bgHandle)

	awaitedHandle, err := reg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
		SessionID: "sess-1", ProjectID: "proj-1", Runner: runner, Mode: bgprocess.JobModeAwaited,
		AllowConcurrent: true,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("awaited under rootA"),
			ProjectDir: rootA,
			Stages:     []exec.Stage{{Name: "sh", Args: []string{"-c", "trap '' TERM; printf ready; sleep 29"}}},
		},
	})
	testutil.FailErr(t, "start awaitedHandle", err)
	ready(awaitedHandle)

	// Start StopUnderRoot and wait until it has marked rootA as detaching and
	// requested the first stop. It stops the jobs one after the other in any order.
	stopErrCh := make(chan error, 1)
	go func() {
		stopErrCh <- reg.Lifecycle.StopUnderRoot(t.Context(), "proj-1", nil, rootA, nil, bgprocess.TerminationRootDetached)
	}()
	testutil.WaitFor(t, "StopUnderRoot requests the first stop", func() bool {
		return slices.ContainsFunc([]string{bgHandle, awaitedHandle}, func(handle string) bool {
			snap, snapErr := reg.Output.ReadRawOutput("sess-1", handle, 0)
			return snapErr == nil && snap.TerminationReason == bgprocess.TerminationRootDetached
		})
	})

	// While StopUnderRoot is actively detaching rootA, both promoting awaitedHandle
	// and launching a new background job under rootA must be refused.
	if promoteErr := reg.Output.Promote(t.Context(), "sess-1", awaitedHandle); !errors.Is(promoteErr, bgprocess.ErrTeardownInProgress) {
		t.Fatalf("Promote during StopUnderRoot = %v, want ErrTeardownInProgress", promoteErr)
	}
	racedHandle, racedErr := reg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
		SessionID: "sess-2", ProjectID: "proj-1", Runner: runner, Mode: bgprocess.JobModeBackground,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("raced bg under rootA"),
			ProjectDir: rootA,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"28"}}},
		},
	})
	if !errors.Is(racedErr, bgprocess.ErrTeardownInProgress) || racedHandle != "" {
		t.Fatalf("StartPipeline during StopUnderRoot = (%q, %v), want (\"\", ErrTeardownInProgress)", racedHandle, racedErr)
	}
	testutil.FailErr(t, "StopUnderRoot", <-stopErrCh)

	for _, h := range []string{bgHandle, awaitedHandle} {
		finished, err := reg.Lifecycle.Await(t.Context(), "sess-1", h, 5*time.Second)
		testutil.FailErr(t, "await "+h, err)
		if !finished {
			t.Fatalf("handle %s escaped StopUnderRoot", h)
		}
		snap, err := reg.Snapshot(t.Context(), "sess-1", h, 0)
		testutil.FailErr(t, "snapshot "+h, err)
		if snap.TerminationReason != bgprocess.TerminationRootDetached {
			t.Fatalf("handle %s termination reason = %q, want root_detached", h, snap.TerminationReason)
		}
	}
}

func TestFenceProjectRefusesCommandsWithProjectBeingDeletedReason(t *testing.T) {
	reg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	runner := hostcmd.NewRunner()
	dir := t.TempDir()

	unfence := reg.Lifecycle.FenceProject("proj-fence")
	_, err := reg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
		SessionID: "sess-1", ProjectID: "proj-fence", Runner: runner, Mode: bgprocess.JobModeBackground,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("fenced start"),
			ProjectDir: dir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"10"}}},
		},
	})
	if !errors.Is(err, bgprocess.ErrTeardownInProgress) {
		t.Fatalf("StartPipeline while fenced err = %v, want ErrTeardownInProgress", err)
	}
	if err == nil || !strings.Contains(err.Error(), "the project is being deleted") {
		t.Fatalf("StartPipeline while fenced err = %v, want message mentioning 'the project is being deleted'", err)
	}
	unfence()

	handle, err := reg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
		SessionID: "sess-1", ProjectID: "proj-fence", Runner: runner, Mode: bgprocess.JobModeBackground,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("after unfence"),
			ProjectDir: dir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"10"}}},
		},
	})
	testutil.FailErr(t, "StartPipeline after unfence", err)
	_, _ = reg.Lifecycle.StopProjectProcess("proj-fence", handle, bgprocess.TerminationStoppedByUser)
}
