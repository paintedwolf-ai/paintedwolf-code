package adapter_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSelectorSupportedAndUnsupportedFixtures(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	fuseSupported := adaptertest.NewMounted(adaptertest.MountedConfig{
		AdapterID: adapter.AdapterFUSELinux,
		TargetOS:  "linux",
		MountProbeFn: func(ctx context.Context, probeDir, backingDir string) (adapter.ReasonCode, string, error) {
			return adapter.ReasonNone, "", nil
		},
	})
	darwinSupported := adaptertest.NewMounted(adaptertest.MountedConfig{
		AdapterID: adapter.AdapterNFSDarwin,
		TargetOS:  "darwin",
		MountProbeFn: func(ctx context.Context, probeDir, backingDir string) (adapter.ReasonCode, string, error) {
			return adapter.ReasonNone, "", nil
		},
	})

	source := filepath.Join(tmp, "source")
	if err := os.MkdirAll(source, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	if err := os.WriteFile(filepath.Join(source, "f.txt"), []byte("f"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	overBudget := func(sel *adapter.Selector) adapter.ChooseRequest {
		sel.BudgetFor = adaptertest.ZeroBudget
		return adapter.ChooseRequest{Probe: adapter.ProbeConfig{RuntimeDir: tmp}, Grants: []adapter.RootGrant{{RootID: "r", SourcePath: source, IsPrimary: true}}}
	}
	selLinux := adapter.NewSelector("linux", fuseSupported, darwinSupported, adapter.NewEagerCopyAdapter())
	linuxChoice, err := selLinux.Choose(ctx, overBudget(selLinux))
	adp, res := linuxChoice.Adapter, linuxChoice.Probe
	if err != nil || !res.Supported || adp.ID() != adapter.AdapterFUSELinux {
		t.Fatalf("expected fuselinux supported, got id=%s supported=%v err=%v", adp.ID(), res.Supported, err)
	}
	if !res.MountExercised || !res.ReadExercised || !res.WriteExercised || !res.BackingDenialVerified || !res.CleanedUp {
		t.Fatalf("incomplete probe steps: %+v", res)
	}
	facts := adp.Facts()
	if facts.PreparationKind != adapter.PreparationMounted || facts.UntouchedSourceVisibility != adapter.VisibilityLive || !facts.SupportsPrivateGit || !facts.SupportsCheckpointBarrier {
		t.Fatalf("unexpected mounted facts: %+v", facts)
	}

	selDarwin := adapter.NewSelector("darwin", fuseSupported, darwinSupported, adapter.NewEagerCopyAdapter())
	darwinChoice, err := selDarwin.Choose(ctx, overBudget(selDarwin))
	adpD, resD := darwinChoice.Adapter, darwinChoice.Probe
	if err != nil || !resD.Supported || adpD.ID() != adapter.AdapterNFSDarwin {
		t.Fatalf("expected nfsdarwin supported, got id=%s supported=%v err=%v", adpD.ID(), resD.Supported, err)
	}

	var deniedCalls atomic.Int32
	mountDeniedAdp := adaptertest.NewMounted(adaptertest.MountedConfig{
		AdapterID: adapter.AdapterFUSELinux,
		TargetOS:  "linux",
		MountProbeFn: func(ctx context.Context, probeDir, backingDir string) (adapter.ReasonCode, string, error) {
			deniedCalls.Add(1)
			return adapter.ReasonMountDenied, "sandbox blocked mount", errors.New("EPERM")
		},
	})
	selDenied := adapter.NewSelector("linux", mountDeniedAdp, darwinSupported, adapter.NewEagerCopyAdapter())
	deniedChoice, err := selDenied.Choose(ctx, overBudget(selDenied))
	var denied *adapter.AdapterError
	if !errors.As(err, &denied) || denied.ReasonCode != adapter.ReasonMountDenied || deniedChoice.Adapter != nil {
		t.Fatalf("permission denial must refuse over-limit preparation: choice=%+v err=%v", deniedChoice, err)
	}
	if deniedCalls.Load() != 1 || deniedChoice.Probe.Attempts != 1 {
		t.Fatalf("permission failure must not be retried: calls=%d attempts=%d", deniedCalls.Load(), deniedChoice.Probe.Attempts)
	}
}

func TestSelectorTransientRetryOnce(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	var transientRecoveredCalls atomic.Int32
	recoveringAdp := adaptertest.NewMounted(adaptertest.MountedConfig{
		AdapterID: adapter.AdapterNFSDarwin,
		TargetOS:  "darwin",
		MountProbeFn: func(ctx context.Context, probeDir, backingDir string) (adapter.ReasonCode, string, error) {
			if transientRecoveredCalls.Add(1) == 1 {
				return adapter.ReasonTransientStartupFailure, "nfsd loopback warm-up timeout", errors.New("timeout")
			}
			return adapter.ReasonNone, "", nil
		},
	})
	source := filepath.Join(tmp, "source")
	if err := os.MkdirAll(source, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	if err := os.WriteFile(filepath.Join(source, "f.txt"), []byte("f"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	overBudget := func(sel *adapter.Selector) adapter.ChooseRequest {
		sel.BudgetFor = adaptertest.ZeroBudget
		return adapter.ChooseRequest{Probe: adapter.ProbeConfig{RuntimeDir: tmp}, Grants: []adapter.RootGrant{{RootID: "r", SourcePath: source, IsPrimary: true}}}
	}
	selRecover := adapter.NewSelector("darwin", nil, recoveringAdp, adapter.NewEagerCopyAdapter())
	recovered, err := selRecover.Choose(ctx, overBudget(selRecover))
	adp, res := recovered.Adapter, recovered.Probe
	if err != nil || !res.Supported || adp.ID() != adapter.AdapterNFSDarwin || res.Attempts != 2 {
		t.Fatalf("expected transient retry to succeed on attempt 2, got id=%s supported=%v attempts=%d err=%v", adp.ID(), res.Supported, res.Attempts, err)
	}

	var persistentTransientCalls atomic.Int32
	failingTransientAdp := adaptertest.NewMounted(adaptertest.MountedConfig{
		AdapterID: adapter.AdapterNFSDarwin,
		TargetOS:  "darwin",
		MountProbeFn: func(ctx context.Context, probeDir, backingDir string) (adapter.ReasonCode, string, error) {
			persistentTransientCalls.Add(1)
			return adapter.ReasonTransientStartupFailure, "persistent port bind contention", errors.New("timeout")
		},
	})
	selFail := adapter.NewSelector("darwin", nil, failingTransientAdp, adapter.NewEagerCopyAdapter())
	failed, err := selFail.Choose(ctx, overBudget(selFail))
	if persistentTransientCalls.Load() != 2 || failed.Probe.Attempts != 2 {
		t.Fatalf("expected exactly 2 attempts (1 retry), got calls=%d attempts=%d", persistentTransientCalls.Load(), failed.Probe.Attempts)
	}
	var aErr *adapter.AdapterError
	if !errors.As(err, &aErr) || aErr.ReasonCode != adapter.ReasonTransientStartupFailure || failed.Adapter != nil {
		t.Fatalf("a transient failure must start no copy: choice=%+v err=%v", failed, err)
	}
}

func TestMountedFixturePrepareCommandAccessBarrierAndRelease(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srcRoot := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(srcRoot, "nested", ".git"), 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	if err := os.WriteFile(filepath.Join(srcRoot, "hello.txt"), []byte("v1"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}

	var mountCalls atomic.Int32
	adp := adaptertest.NewMounted(adaptertest.MountedConfig{
		AdapterID: adapter.AdapterNFSDarwin,
		TargetOS:  "darwin",
		MountProbeFn: func(ctx context.Context, probeDir, backingDir string) (adapter.ReasonCode, string, error) {
			return adapter.ReasonNone, "", nil
		},
		MountViewFn: func(ctx context.Context, viewID string, roots []adapter.PreparedRoot) error {
			mountCalls.Add(1)
			return nil
		},
	})

	held := func(context.Context, string) error { return nil }
	view, err := adp.Prepare(ctx, adapter.PrepareRequest{
		QuiesceHook: held, FlushClientHook: held,
		ViewID:     "view-mounted-1",
		RuntimeDir: filepath.Join(tmp, "runtime"),
		Grants: []adapter.RootGrant{
			{RootID: "main", Label: "main", SourcePath: srcRoot, IsPrimary: true},
		},
	})
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	// Mounted Prepare must not discover nested repositories or read lower directories.
	if st := view.Core.Stats(); st.LowerDirReads != 0 || st.LowerLookups != 0 {
		t.Fatalf("mounted Prepare must not scan lower directories, got stats=%+v", st)
	}

	ca1, err := adp.CommandAccess(view.ViewID)
	if err != nil {
		t.Fatalf("CommandAccess 1 failed: %v", err)
	}
	ca2, err := adp.CommandAccess(view.ViewID)
	if err != nil {
		t.Fatalf("CommandAccess 2 failed: %v", err)
	}
	if mountCalls.Load() != 1 || ca1.AccessCount != 1 || ca2.AccessCount != 2 {
		t.Fatalf("CommandAccess must not remount: mountCalls=%d ca1=%d ca2=%d", mountCalls.Load(), ca1.AccessCount, ca2.AccessCount)
	}

	receipt, releaseBarrier, err := adp.CheckpointBarrier(ctx, view.ViewID)
	if err != nil {
		t.Fatalf("CheckpointBarrier failed: %v", err)
	}
	if !receipt.WritersQuiesced || !receipt.OperationsDrained || !receipt.DirtyDataFlushed || !receipt.WritableMappingsFlushed {
		t.Fatalf("incomplete barrier receipt: %+v", receipt)
	}
	// Mutations must be blocked while barrier is active.
	if _, mErr := view.Core.WriteFile(layeredfs.QualifiedPath{RootID: "main", Rel: "hello.txt"}, []byte("v2"), 0o644); !errors.Is(mErr, layeredfs.ErrBarrierActive) {
		t.Fatalf("expected ErrBarrierActive during barrier, got %v", mErr)
	}
	if err := releaseBarrier(); err != nil {
		t.Fatalf("releaseBarrier failed: %v", err)
	}
	if _, mErr := view.Core.WriteFile(layeredfs.QualifiedPath{RootID: "main", Rel: "hello.txt"}, []byte("v2"), 0o644); mErr != nil {
		t.Fatalf("write after barrier release failed: %v", mErr)
	}

	relReceipt, err := adp.Release(ctx, view.ViewID)
	if err != nil || !relReceipt.Settled {
		t.Fatalf("Release failed: receipt=%+v err=%v", relReceipt, err)
	}
}

func TestBarrierFailureReleasesBarrierAndCleanupFailureHonesty(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srcRoot := filepath.Join(tmp, "src")
	_ = os.MkdirAll(srcRoot, 0o755)

	adp := adapter.NewEagerCopyAdapter()

	view, err := adp.Prepare(ctx, adapter.PrepareRequest{
		ViewID:     "view-barrier-fail",
		RuntimeDir: filepath.Join(tmp, "rt"),
		Grants:     []adapter.RootGrant{{RootID: "r1", SourcePath: srcRoot, IsPrimary: true}},
		FlushClientHook: func(ctx context.Context, viewID string) error {
			return errors.New("mmap msync EIO")
		},
	})
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}

	_, _, bErr := adp.CheckpointBarrier(ctx, view.ViewID)
	if bErr == nil {
		t.Fatalf("expected barrier failure when FlushClientHook fails")
	}
	// Verify the barrier was released on the failure path so the view is not stuck locked.
	if _, wErr := view.Core.WriteFile(layeredfs.QualifiedPath{RootID: "r1", Rel: "after-fail.txt"}, []byte("ok"), 0o644); wErr != nil {
		t.Fatalf("barrier was not released on failure path: %v", wErr)
	}

	// Verify deadline expiration is not treated as proof of cleanup.
	expiredCtx, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	relReceipt, rErr := adp.Release(expiredCtx, view.ViewID)
	if rErr == nil || relReceipt.Settled || relReceipt.ReasonCode != adapter.ReasonCleanupFailed {
		t.Fatalf("expected unsettled release on expired deadline, got receipt=%+v err=%v", relReceipt, rErr)
	}
}

func TestActiveWorkerDataSurvivesAdapterFailure(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srcRoot := filepath.Join(tmp, "src")
	_ = os.MkdirAll(srcRoot, 0o755)
	_ = os.WriteFile(filepath.Join(srcRoot, "tracked.txt"), []byte("original"), 0o644)

	primaryAdp := adaptertest.NewMounted(adaptertest.MountedConfig{
		AdapterID: adapter.AdapterNFSDarwin,
		TargetOS:  "darwin",
		MountProbeFn: func(ctx context.Context, probeDir, backingDir string) (adapter.ReasonCode, string, error) {
			return adapter.ReasonNone, "", nil
		},
	})
	sel := adapter.NewSelector("darwin", nil, primaryAdp, adapter.NewEagerCopyAdapter())
	sel.BudgetFor = adaptertest.ZeroBudget
	grants := []adapter.RootGrant{{RootID: "root", SourcePath: srcRoot, IsPrimary: true}}
	choice, err := sel.Choose(ctx, adapter.ChooseRequest{Probe: adapter.ProbeConfig{RuntimeDir: tmp}, Grants: grants})
	if err != nil || choice.Adapter.ID() != adapter.AdapterNFSDarwin {
		t.Fatalf("Choose failed: %v", err)
	}
	view, err := choice.Adapter.Prepare(ctx, adapter.PrepareRequest{ViewID: "active-worker-1", RuntimeDir: filepath.Join(tmp, "runtime"), Grants: grants})
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	sel.Registry.Register(view, choice.Adapter)

	// Mutate active worker view.
	qp := layeredfs.QualifiedPath{RootID: "root", Rel: "tracked.txt"}
	if _, err := view.Core.WriteFile(qp, []byte("worker-mutated-data"), 0o644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	// Silent transition without checkpoint reconstruction must be refused and preserve data.
	recovery, recErr := sel.Registry.RecoverOrTransition(ctx, view.ViewID, adapter.ReasonCleanupFailed, nil, false)
	if recErr == nil {
		t.Fatalf("expected RecoverOrTransition without checkpoint reconstruction to return error")
	}
	var aErr *adapter.AdapterError
	if !errors.As(recErr, &aErr) || aErr.ReasonCode != adapter.ReasonActiveViewMutated {
		t.Fatalf("expected ReasonActiveViewMutated, got %v", recErr)
	}
	if !recovery.Mutated || !recovery.RequiresCheckpointReconstruction || len(recovery.PreservedChanges) != 1 {
		t.Fatalf("expected mutated state to be preserved, got %+v", recovery)
	}

	// Unsupported replacement adapter must not erase active worker data.
	unsupportedReplacement := adaptertest.NewMounted(adaptertest.MountedConfig{
		AdapterID: adapter.AdapterFUSELinux,
		TargetOS:  "linux",
		MountProbeFn: func(ctx context.Context, probeDir, backingDir string) (adapter.ReasonCode, string, error) {
			return adapter.ReasonUnsupportedKernel, "no fuse", errors.New("enosys")
		},
	})
	rec2, recErr2 := sel.Registry.RecoverOrTransition(ctx, view.ViewID, adapter.ReasonCleanupFailed, unsupportedReplacement, true)
	if recErr2 == nil || len(rec2.PreservedChanges) != 1 {
		t.Fatalf("expected unsupported replacement error with preserved changes, got rec=%+v err=%v", rec2, recErr2)
	}
	gotBytes, err := view.Core.ReadFile(qp)
	if err != nil || string(gotBytes) != "worker-mutated-data" {
		t.Fatalf("active worker data was lost after unsupported replacement: %q err=%v", string(gotBytes), err)
	}
}
