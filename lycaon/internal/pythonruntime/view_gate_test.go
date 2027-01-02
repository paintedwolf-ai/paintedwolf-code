package pythonruntime

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestViewGateOneWayAndControlBridge(t *testing.T) {
	t.Parallel()

	gate := NewViewGate()
	if gate.Active() {
		t.Fatal("new gate must start inactive")
	}
	activatedCount := 0
	gate.OnActivate(func() { activatedCount++ })

	bridge := newControlBridgeFS(gate, nil, nil, nil)

	// Stat and directory open/readdir must not activate.
	if st, errno := bridge.Stat(GuestActivateFile); errno != 0 || st.Mode != 0o400 {
		t.Fatalf("stat activate: st=%+v errno=%v", st, errno)
	}
	if dir, errno := bridge.OpenFile(".", experimentalsys.O_RDONLY, 0); errno != 0 {
		t.Fatalf("open bridge dir: %v", errno)
	} else {
		_, _ = dir.Readdir(-1)
		_ = dir.Close()
	}
	if gate.Active() || activatedCount != 0 {
		t.Fatal("stat/readdir must not activate ViewGate")
	}

	// Write open must be refused without activating.
	if _, errno := bridge.OpenFile(GuestActivateFile, experimentalsys.O_WRONLY, 0); errno != experimentalsys.EACCES {
		t.Fatalf("write open activate: got %v, want EACCES", errno)
	}
	// Directory open on regular activation file must return ENOTDIR without activating.
	if _, errno := bridge.OpenFile(GuestActivateFile, experimentalsys.O_RDONLY|experimentalsys.O_DIRECTORY, 0); errno != experimentalsys.ENOTDIR {
		t.Fatalf("O_DIRECTORY open activate: got %v, want ENOTDIR", errno)
	}
	// Raw parent traversal into activate must return EPERM without activating.
	if _, errno := bridge.OpenFile("../.pw_http/activate", experimentalsys.O_RDONLY, 0); errno != experimentalsys.EPERM {
		t.Fatalf("raw traversal activate: got %v, want EPERM", errno)
	}
	if gate.Active() {
		t.Fatal("refused opens must not activate ViewGate")
	}

	// First read-only open activates atomically and returns an EOF handle.
	f, errno := bridge.OpenFile(GuestActivateFile, experimentalsys.O_RDONLY, 0)
	if errno != 0 {
		t.Fatalf("first read-only open activate: %v", errno)
	}
	buf := make([]byte, 8)
	if n, rerr := f.Read(buf); n != 0 || rerr != 0 {
		t.Fatalf("activate read: n=%d err=%v, want EOF", n, rerr)
	}
	if _, werr := f.Write([]byte("x")); werr != experimentalsys.EACCES {
		t.Fatalf("activate write: got %v, want EACCES", werr)
	}
	_ = f.Close()

	if !gate.Active() || activatedCount != 1 {
		t.Fatalf("gate active=%v count=%d, want true/1", gate.Active(), activatedCount)
	}

	// Subsequent opens are rejected and do not re-trigger subscribers.
	if _, errno := bridge.OpenFile(GuestActivateFile, experimentalsys.O_RDONLY, 0); errno != experimentalsys.EACCES {
		t.Fatalf("second open activate: got %v, want EACCES", errno)
	}
	if activatedCount != 1 {
		t.Fatalf("subscriber fired %d times, want 1", activatedCount)
	}
}

func TestWorkspaceSysFSPreActivationSeparation(t *testing.T) {
	t.Parallel()

	gate := NewViewGate()
	acc := NewExecutionAccounting()
	obs := &countingObserver{}
	adapter := newMemWorkspaceAdapter(map[string][]byte{"secret.txt": []byte("hidden")})

	wsFS := NewWorkspaceSysFS(WorkspaceSysFSConfig{
		Context:     context.Background(),
		ExecutionID: "pre-act-test",
		Namespace:   NamespaceWorkspace,
		RootID:      "root-1",
		Adapter:     adapter,
		Observer:    obs,
		ViewGate:    gate,
		Accounting:  acc,
	})

	// Preopen metadata works without enumerating or calling observer/adapter.
	if st, errno := wsFS.Stat("."); errno != 0 || !st.Mode.IsDir() {
		t.Fatalf("pre-activation Stat(.): st=%+v errno=%v", st, errno)
	}
	dirFile, errno := wsFS.OpenFile(".", experimentalsys.O_RDONLY, 0)
	if errno != 0 {
		t.Fatalf("pre-activation OpenFile(.): %v", errno)
	}
	if _, rerr := dirFile.Readdir(-1); rerr != experimentalsys.EACCES {
		t.Fatalf("pre-activation Readdir(.): got %v, want EACCES", rerr)
	}
	_ = dirFile.Close()

	// File lookups before activation return ENOENT without touching observer.
	if _, errno := wsFS.Stat("secret.txt"); errno != experimentalsys.ENOENT {
		t.Fatalf("pre-activation Stat(secret.txt): got %v, want ENOENT", errno)
	}
	if _, errno := wsFS.OpenFile("secret.txt", experimentalsys.O_RDONLY, 0); errno != experimentalsys.ENOENT {
		t.Fatalf("pre-activation OpenFile(secret.txt): got %v, want ENOENT", errno)
	}
	if obs.admitted != 0 {
		t.Fatalf("observer saw %d calls before activation, want 0", obs.admitted)
	}

	// After one-way activation, normal admission and reads succeed.
	gate.Activate()
	f, errno := wsFS.OpenFile("secret.txt", experimentalsys.O_RDONLY, 0)
	if errno != 0 {
		t.Fatalf("post-activation OpenFile(secret.txt): %v", errno)
	}
	_ = f.Close()
	if obs.admitted == 0 {
		t.Fatal("observer must see operations after activation")
	}
}

type countingObserver struct {
	admitted int
}

func (c *countingObserver) Admit(_ context.Context, _ ReachedOperation) (OperationDecision, error) {
	c.admitted++
	return OperationDecision{Kind: DecisionAllow}, nil
}

func (c *countingObserver) RecordOutcome(_ context.Context, _ string, _ OperationOutcome) {}

func TestValidateInvocationMounts(t *testing.T) {
	t.Parallel()

	// Root "/" is allowed (reserved subtrees take precedence during lookup).
	if err := validateInvocationMounts([]MountSpec{{GuestPath: "/"}}); err != nil {
		t.Fatalf("slash mount should be valid: %v", err)
	}
	// Reserved subtrees and descendants are rejected.
	for _, bad := range []string{"/dev", "/dev/sub", "/packages", "/packages/x", "/usr/local/lib", "/usr/local/lib/py", "/.pw_http", "/.pw_http/x"} {
		if err := validateInvocationMounts([]MountSpec{{GuestPath: bad}}); err == nil {
			t.Fatalf("reserved mount %q should be rejected", bad)
		}
	}
	// Duplicate guest paths are rejected.
	if err := validateInvocationMounts([]MountSpec{{GuestPath: "/a"}, {GuestPath: "/a/"}}); err == nil {
		t.Fatal("duplicate guest mount should be rejected")
	}
	// Sanity check unused import.
	_ = fs.ModeDir
}

func TestCleanupStaleScratchRespectsOSHeldLease(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	lease, err := createLeasedScratchDir(root, nil)
	if err != nil {
		t.Fatalf("createLeasedScratchDir: %v", err)
	}
	defer lease.Release()
	activeDir := lease.Dir()

	// Guest cleanup of temp contents inside activeDir cannot remove or touch the
	// sibling lease file outside activeDir.
	ctfs, err := NewConfinedTempFS(activeDir, false, nil)
	if err != nil {
		t.Fatalf("NewConfinedTempFS: %v", err)
	}
	defer func() { _ = ctfs.Close() }()
	f, errno := ctfs.OpenFile("scratch.tmp", experimentalsys.O_RDWR|experimentalsys.O_CREAT, 0o600)
	if errno != 0 {
		t.Fatalf("open scratch.tmp: %v", errno)
	}
	_ = f.Close()
	if uerr := ctfs.Unlink("scratch.tmp"); uerr != 0 {
		t.Fatalf("unlink scratch.tmp: %v", uerr)
	}

	// Create an orphaned directory (no active lease).
	orphanDir := filepath.Join(root, "pw-py-scratch-orphan")
	if err := os.Mkdir(orphanDir, 0o700); err != nil {
		t.Fatalf("Mkdir orphan: %v", err)
	}

	removed, err := CleanOrphanedScratchDirs(root)
	if err != nil {
		t.Fatalf("CleanOrphanedScratchDirs: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1 (orphan only)", removed)
	}
	if _, err := os.Stat(activeDir); err != nil {
		t.Fatalf("active leased dir was unexpectedly removed: %v", err)
	}
	if _, err := os.Stat(orphanDir); !os.IsNotExist(err) {
		t.Fatalf("orphan dir still exists: %v", err)
	}
}

func TestConfinedTempFSRejectsHardLinkBeforeTruncateAndStaleHandles(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	tracked := filepath.Join(base, "tracked.txt")
	if err := os.WriteFile(tracked, []byte("KEEP_ME"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	tmpDir := filepath.Join(base, "tmp")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	if err := os.Link(tracked, filepath.Join(tmpDir, "hardlink.txt")); err != nil {
		testutil.FailErr(t, "os.Link failed", err)
	}

	stale := false
	ctfs, err := NewConfinedTempFS(tmpDir, false, func() error {
		if stale {
			return os.ErrPermission
		}
		return nil
	})
	testutil.FailErr(t, "NewConfinedTempFS failed", err)
	defer func() { _ = ctfs.Close() }()

	// Opening an existing hard link with O_WRONLY|O_TRUNC must fail WITHOUT truncating tracked.txt!
	if f, errno := ctfs.OpenFile("hardlink.txt", experimentalsys.O_WRONLY|experimentalsys.O_TRUNC, 0o600); errno == 0 {
		_ = f.Close()
		t.Fatal("expected hard link open with O_TRUNC to be rejected")
	}
	got, err := os.ReadFile(tracked)
	if err != nil || string(got) != "KEEP_ME" {
		t.Fatalf("tracked.txt was modified/truncated via hard link: got %q err=%v", string(got), err)
	}

	// Open a normal temp file, then mark directory stale -> already-open handle writes/truncates/utimens must fail!
	f, errno := ctfs.OpenFile("own.txt", experimentalsys.O_RDWR|experimentalsys.O_CREAT, 0o600)
	if errno != 0 {
		t.Fatalf("open own.txt: %v", errno)
	}
	defer func() { _ = f.Close() }()
	if _, werr := f.Write([]byte("ok")); werr != 0 {
		t.Fatalf("initial write: %v", werr)
	}
	stale = true
	if _, werr := f.Write([]byte("more")); werr == 0 {
		t.Fatal("expected write on stale handle to fail closed")
	}
	if terr := f.Truncate(0); terr == 0 {
		t.Fatal("expected truncate on stale handle to fail closed")
	}
	if uerr := f.Utimens(1_000_000_000, 1_000_000_000); uerr == 0 {
		t.Fatal("expected utimens on stale handle to fail closed")
	}
}

func TestSharedAccountingSpansMultiRootMountsForBudgetAndUnclosedWriters(t *testing.T) {
	t.Parallel()

	t.Run("unclosed writer on second mount tracked independently without budget stop", func(t *testing.T) {
		t.Parallel()
		gate := NewViewGate()
		gate.Activate()
		latch := NewStopLatch(nil)
		meter := NewWorkMeter(0, 0, 1024, latch)
		acc := NewExecutionAccounting()

		mountA := NewWorkspaceSysFS(WorkspaceSysFSConfig{
			Context:     context.Background(),
			ExecutionID: "multi-root-unclosed",
			Namespace:   NamespaceWorkspace,
			RootID:      "root-a",
			Adapter:     newMemWorkspaceAdapter(map[string][]byte{"a.txt": []byte("")}),
			Meter:       meter,
			Latch:       latch,
			ViewGate:    gate,
			Accounting:  acc,
		})
		mountB := NewWorkspaceSysFS(WorkspaceSysFSConfig{
			Context:     context.Background(),
			ExecutionID: "multi-root-unclosed",
			Namespace:   NamespaceWorkspace,
			RootID:      "root-b",
			Adapter:     newMemWorkspaceAdapter(map[string][]byte{"b.txt": []byte("")}),
			Meter:       meter,
			Latch:       latch,
			ViewGate:    gate,
			Accounting:  acc,
		})

		fa, errno := mountA.OpenFile("a.txt", experimentalsys.O_WRONLY|experimentalsys.O_CREAT|experimentalsys.O_TRUNC, 0o644)
		if errno != 0 {
			t.Fatalf("open mountA/a.txt: %v", errno)
		}
		if _, werr := fa.Write([]byte("done")); werr != 0 {
			t.Fatalf("write mountA/a.txt: %v", werr)
		}
		_ = fa.Close()
		if acc.OpenWriteDescriptors() != 0 {
			t.Fatalf("open write descriptors after mountA close = %d, want 0", acc.OpenWriteDescriptors())
		}

		// Leave writer on mountB open while budget/latch remain clean.
		fb, errno := mountB.OpenFile("b.txt", experimentalsys.O_WRONLY|experimentalsys.O_CREAT|experimentalsys.O_TRUNC, 0o644)
		if errno != 0 {
			t.Fatalf("open mountB/b.txt: %v", errno)
		}
		if _, werr := fb.Write([]byte("open")); werr != 0 {
			t.Fatalf("write mountB/b.txt: %v", werr)
		}
		if latch.Stopped() {
			t.Fatalf("unexpected stop latch in unclosed-writer case: %+v", latch.Stop())
		}
		if acc.OpenWriteDescriptors() != 1 {
			t.Fatalf("open write descriptors with unclosed mountB writer = %d, want 1", acc.OpenWriteDescriptors())
		}
		_ = fb.Close()
		if acc.OpenWriteDescriptors() != 0 {
			t.Fatalf("open write descriptors after mountB close = %d, want 0", acc.OpenWriteDescriptors())
		}
	})

	t.Run("shared staged-byte budget spans two mounts and latches stop", func(t *testing.T) {
		t.Parallel()
		gate := NewViewGate()
		gate.Activate()
		latch := NewStopLatch(nil)
		meter := NewWorkMeter(0, 0, 16, latch)
		acc := NewExecutionAccounting()

		mountA := NewWorkspaceSysFS(WorkspaceSysFSConfig{
			Context:     context.Background(),
			ExecutionID: "multi-root-budget",
			Namespace:   NamespaceWorkspace,
			RootID:      "root-a",
			Adapter:     newMemWorkspaceAdapter(map[string][]byte{"a.txt": []byte("")}),
			Meter:       meter,
			Latch:       latch,
			ViewGate:    gate,
			Accounting:  acc,
		})
		mountB := NewWorkspaceSysFS(WorkspaceSysFSConfig{
			Context:     context.Background(),
			ExecutionID: "multi-root-budget",
			Namespace:   NamespaceWorkspace,
			RootID:      "root-b",
			Adapter:     newMemWorkspaceAdapter(map[string][]byte{"b.txt": []byte("")}),
			Meter:       meter,
			Latch:       latch,
			ViewGate:    gate,
			Accounting:  acc,
		})

		fa, errno := mountA.OpenFile("a.txt", experimentalsys.O_WRONLY|experimentalsys.O_CREAT|experimentalsys.O_TRUNC, 0o644)
		if errno != 0 {
			t.Fatalf("open mountA/a.txt: %v", errno)
		}
		if _, werr := fa.Write([]byte("0123456789")); werr != 0 {
			t.Fatalf("write mountA/a.txt (10B): %v", werr)
		}
		_ = fa.Close()

		fb, errno := mountB.OpenFile("b.txt", experimentalsys.O_WRONLY|experimentalsys.O_CREAT|experimentalsys.O_TRUNC, 0o644)
		if errno != 0 {
			t.Fatalf("open mountB/b.txt: %v", errno)
		}
		if _, werr := fb.Write([]byte("0123456789")); werr == 0 {
			t.Fatal("expected shared staged-byte budget exhaustion across mountA + mountB (>16B)")
		}
		if !latch.Stopped() {
			t.Fatal("expected shared StopLatch to trigger when cross-root staged budget is exceeded")
		}
		_ = fb.Close()
	})
}

type countingDeterministicEntropy struct {
	reads int
}

func (e *countingDeterministicEntropy) Reader() io.Reader {
	e.reads++
	return zeroReader{}
}

func (*countingDeterministicEntropy) ScratchDirSeed() uint64 { return 0 }

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

type plainCustomEntropy struct{}

func (plainCustomEntropy) Reader() io.Reader { return zeroReader{} }

func TestDeterministicScratchCollisionsIsolationAndDisposal(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ent := &countingDeterministicEntropy{}

	// 1. Occupied directory collision under explicit ScratchDirSeed opt-in:
	//    two concurrent allocations land on distinct slots (0 and 1).
	lease1, err := createLeasedScratchDir(root, ent)
	if err != nil {
		t.Fatalf("createLeasedScratchDir (slot 0): %v", err)
	}
	if lease1.Dir() != scratchCandidatePath(root, 0, 0) {
		t.Fatalf("lease1.Dir() = %q, want slot 0", lease1.Dir())
	}
	lease2, err := createLeasedScratchDir(root, ent)
	if err != nil {
		t.Fatalf("createLeasedScratchDir (slot 1): %v", err)
	}
	if lease2.Dir() != scratchCandidatePath(root, 0, 1) {
		t.Fatalf("lease2.Dir() = %q, want slot 1", lease2.Dir())
	}

	// Isolation: files in lease1 and lease2 are independent.
	if err := os.WriteFile(filepath.Join(lease1.Dir(), "marker.txt"), []byte("one"), 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if err := os.WriteFile(filepath.Join(lease2.Dir(), "marker.txt"), []byte("two"), 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}

	// Independent disposal: releasing lease1 leaves lease2 intact.
	lease1.Release()
	if _, statErr := os.Stat(lease1.Dir()); !os.IsNotExist(statErr) {
		t.Fatalf("lease1 dir still exists after Release: %v", statErr)
	}
	got2, err := os.ReadFile(filepath.Join(lease2.Dir(), "marker.txt"))
	if err != nil || string(got2) != "two" {
		t.Fatalf("lease2 affected by lease1 Release: %q, %v", string(got2), err)
	}
	lease2.Release()
	if _, statErr := os.Stat(lease2.Dir()); !os.IsNotExist(statErr) {
		t.Fatalf("lease2 dir still exists after Release: %v", statErr)
	}

	// No guest WASI random_get bytes were consumed by scratch naming.
	if ent.reads != 0 {
		t.Fatalf("deterministic scratch naming consumed %d Entropy.Reader() calls, want 0", ent.reads)
	}

	// Custom Entropy without ScratchDirSeed (and &CryptoEntropy{}) still uses
	// independent random seeds rather than deterministic slot 0.
	for _, nonSeeder := range []Entropy{&CryptoEntropy{}, plainCustomEntropy{}} {
		seedA, err := scratchDirSeed(nonSeeder)
		if err != nil {
			t.Fatalf("scratchDirSeed(%T): %v", nonSeeder, err)
		}
		seedB, err := scratchDirSeed(nonSeeder)
		if err != nil {
			t.Fatalf("scratchDirSeed(%T) second: %v", nonSeeder, err)
		}
		if seedA == 0 && seedB == 0 {
			t.Fatalf("expected random seeds for %T, got two zeros", nonSeeder)
		}
	}
}
