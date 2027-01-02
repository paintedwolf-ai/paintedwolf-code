//go:build darwin

package nfsdarwin_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/nfsdarwin"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/nfsserver"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/mappedfile"
	nfs "github.com/willscott/go-nfs"
)

func TestBoundedClientFlushSkipsUntouchedUnreadableAndSpecialFiles(t *testing.T) {

	tmp := t.TempDir()
	trunkDir := filepath.Join(tmp, "trunk")
	if err := os.MkdirAll(trunkDir, 0o755); err != nil {
		t.Fatalf("mkdir trunk: %v", err)
	}
	unreadablePath := filepath.Join(trunkDir, "unreadable-0000.txt")
	if err := os.WriteFile(unreadablePath, []byte("secret-unreadable\n"), 0o600); err != nil {
		t.Fatalf("write unreadable: %v", err)
	}
	if err := os.Chmod(unreadablePath, 0o000); err != nil {
		t.Fatalf("chmod 0000: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadablePath, 0o600) })

	fifoPath := filepath.Join(trunkDir, "untouched.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	for i := range 10 {
		p := filepath.Join(trunkDir, fmt.Sprintf("untouched-%03d.txt", i))
		if err := os.WriteFile(p, []byte("untouched\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	if err := os.WriteFile(filepath.Join(trunkDir, "work.txt"), []byte("initial-work\n"), 0o644); err != nil {
		t.Fatalf("write work.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(trunkDir, "mapped.txt"), []byte("0123456789abcdef\n"), 0o644); err != nil {
		t.Fatalf("write mapped.txt: %v", err)
	}

	filesSmall, dirsSmall := runBoundedFlushPublishPass(t, tmp, trunkDir, "small")

	for i := 10; i < 210; i++ {
		p := filepath.Join(trunkDir, fmt.Sprintf("untouched-%03d.txt", i))
		if err := os.WriteFile(p, []byte("untouched-extra\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	filesLarge, dirsLarge := runBoundedFlushPublishPass(t, tmp, trunkDir, "large")

	if filesSmall != filesLarge || dirsSmall != dirsLarge {
		t.Fatalf("expected identical bounded sync counts across 10 vs 210 untouched trunk files, got small=(%d,%d) large=(%d,%d)", filesSmall, dirsSmall, filesLarge, dirsLarge)
	}
	if filesLarge != 2 || dirsLarge != 1 {
		t.Fatalf("expected exactly 2 modified files and 1 mount root dir synced, got files=%d dirs=%d", filesLarge, dirsLarge)
	}
}

func runBoundedFlushPublishPass(t *testing.T, tmp, trunkDir, label string) (filesSynced, dirsSynced int) {
	t.Helper()
	adp := nfsdarwin.New(nfsdarwin.Config{})
	viewID := "view-bounded-" + label
	prep, err := adp.Prepare(t.Context(), adapter.PrepareRequest{
		ViewID: viewID, BackingDir: filepath.Join(tmp, "backing-"+label), RuntimeDir: filepath.Join(tmp, "runtime-"+label),
		QuiesceHook: adaptertest.NoHook, FlushClientHook: adaptertest.NoHook,
		Grants: []adapter.RootGrant{{RootID: "primary", Label: "primary", SourcePath: trunkDir, IsPrimary: true}},
	})
	if err != nil {
		t.Fatalf("Prepare %s: %v", viewID, err)
	}
	releaseWhenDone(t, adp, viewID)

	wantWork := []byte("native-write-" + label + "\n")
	if err := os.WriteFile(filepath.Join(prep.PrimaryWorkPath, "work.txt"), wantWork, 0o644); err != nil {
		t.Fatalf("WriteFile work.txt: %v", err)
	}
	mapping := mappedfile.Map(t, filepath.Join(prep.PrimaryWorkPath, "mapped.txt"), 17)
	wantMapped := []byte("mmap-bound-" + label[:5] + "\n")
	if err := mapping.Write(wantMapped); err != nil {
		t.Fatalf("write mapping: %v", err)
	}

	if err := adp.SetBarrierHooks(viewID, adaptertest.NoHook, func(_ context.Context, _ string) error {
		return mapping.Sync()
	}); err != nil {
		t.Fatalf("SetBarrierHooks: %v", err)
	}

	cpStore, err := checkpoint.NewStore(filepath.Join(tmp, "cp-store-"+label))
	if err != nil {
		t.Fatalf("checkpoint.NewStore: %v", err)
	}
	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core: prep.Core, Store: cpStore, WorkerID: "worker-" + label, TaskID: "task-" + label,
		ProjectID: "proj-" + label, SourceGeneration: "gen-1",
		SelectedRoots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: trunkDir, IsPrimary: true}},
		Callbacks:     adaptertest.BarrierCallbacks(adp, viewID),
	})
	if err != nil {
		t.Fatalf("checkpoint.NewPublisher: %v", err)
	}
	cpID := "cp-" + label
	if _, err := pub.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: cpID, Trigger: checkpoint.TriggerExplicitCapture}); err != nil {
		t.Fatalf("Publish %s: %v", cpID, err)
	}
	if got := readCheckpointEntryBlob(t, cpStore, cpID, "work.txt"); !bytes.Equal(got, wantWork) {
		t.Fatalf("work.txt blob mismatch: got %q want %q", string(got), string(wantWork))
	}
	if got := readCheckpointEntryBlob(t, cpStore, cpID, "mapped.txt"); !bytes.Equal(got, wantMapped) {
		t.Fatalf("mapped.txt blob mismatch: got %q want %q", string(got), string(wantMapped))
	}
	return adp.LastFlushStatsForView(viewID)
}

func TestBarrierDrainCancellationAndPerViewIsolationAndGateRetention(t *testing.T) {
	tmp := t.TempDir()
	trunkDir := filepath.Join(tmp, "trunk")
	if err := os.MkdirAll(trunkDir, 0o755); err != nil {
		t.Fatalf("mkdir trunk: %v", err)
	}
	if err := os.WriteFile(filepath.Join(trunkDir, "shared.txt"), []byte("seed\n"), 0o644); err != nil {
		t.Fatalf("write shared.txt: %v", err)
	}

	writeEntered := make(chan string, 4)
	releaseHeldWrite := make(chan struct{})
	fi := &nfsserver.FaultInjector{
		OnWrite: func(viewID string, _ layeredfs.QualifiedPath, offset uint64, _ int, _ nfsserver.WriteStability) error {
			if offset != 0 {
				return nil
			}
			writeEntered <- viewID
			<-releaseHeldWrite
			return nil
		},
	}

	adp := nfsdarwin.New(nfsdarwin.Config{FaultInjector: fi})
	const viewA = "view-cancel-A"
	_, err := adp.Prepare(t.Context(), adapter.PrepareRequest{
		ViewID: viewA, BackingDir: filepath.Join(tmp, "backing-A"), RuntimeDir: filepath.Join(tmp, "runtime-A"),
		QuiesceHook: adaptertest.NoHook, FlushClientHook: adaptertest.NoHook,
		Grants: []adapter.RootGrant{{RootID: "primary", Label: "primary", SourcePath: trunkDir, IsPrimary: true}},
	})
	if err != nil {
		t.Fatalf("Prepare viewA: %v", err)
	}
	releaseWhenDone(t, adp, viewA)

	srv := adp.ServerForView(viewA)
	uid, gid := uint32(os.Getuid()), uint32(os.Getgid())

	verifySharedServerPerViewIsolation(t, tmp, trunkDir, adp, srv, viewA, uid, gid, writeEntered, releaseHeldWrite)

	releaseHeldWrite = make(chan struct{})
	exportPath := extraTestExport(t, srv, viewA, uid, gid)
	connA, rootFHA := mountTestNFSConn(t, srv, exportPath, uid, gid)
	if handshake, ok := srv.LastMountHandshake(exportPath); !ok || !handshake.Mounted {
		t.Fatalf("mounted export has no mounted handshake: %+v", handshake)
	}
	defer func() { _ = connA.Close() }()
	fileFHA := lookupTestNFSFile(t, connA, rootFHA, "shared.txt", uid, gid)

	probeA, probeRootA := mountTestNFSConn(t, srv, extraTestExport(t, srv, viewA, uid, gid), uid, gid)
	defer func() { _ = probeA.Close() }()
	probeFHA := lookupTestNFSFile(t, probeA, probeRootA, "shared.txt", uid, gid)

	writeDoneA := make(chan nfs.NFSStatus, 1)
	go func() {
		writeDoneA <- sendTestNFSWrite(t, connA, fileFHA, 0, []byte("held-on-A\n"), uint32(nfsserver.Unstable), uid, gid)
	}()
	if gotView := <-writeEntered; gotView != viewA {
		t.Fatalf("expected held write on %s, got %s", viewA, gotView)
	}

	cancelCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	barrierErrCh := make(chan error, 1)
	go func() {
		_, _, err := adp.CheckpointBarrier(cancelCtx, viewA)
		barrierErrCh <- err
	}()
	// A second write is turned away once the barrier has closed the view, and the
	// barrier cannot pass while the held write is in flight.
	for {
		st := sendTestNFSWrite(t, probeA, probeFHA, 64, []byte("probe"), uint32(nfsserver.Unstable), uid, gid)
		if st == nfs.NFSStatusJukebox {
			break
		}
		if st != nfs.NFSStatusOk {
			t.Fatalf("probe write on viewA = %v", st)
		}
		select {
		case err := <-barrierErrCh:
			t.Fatalf("CheckpointBarrier returned before cancel while write was held: %v", err)
		default:
		}
	}
	select {
	case err := <-barrierErrCh:
		t.Fatalf("CheckpointBarrier returned before cancel while write was held: %v", err)
	default:
	}
	cancel()
	cancelErr := testutil.Receive(t, "canceled CheckpointBarrier result", barrierErrCh)
	var aErr *adapter.AdapterError
	if !errors.As(cancelErr, &aErr) || aErr.ReasonCode != adapter.ReasonContextCanceled {
		t.Fatalf("expected CheckpointBarrier cancellation to return ReasonContextCanceled, got %v", cancelErr)
	}

	close(releaseHeldWrite)
	if st := testutil.Receive(t, "held write on viewA", writeDoneA); st != nfs.NFSStatusOk {
		t.Fatalf("expected held write on viewA to complete after cancel, got %v", st)
	}
	// Verify cancellation cleared the admission gate so new writes on viewA succeed immediately.
	if st := sendTestNFSWrite(t, connA, fileFHA, 0, []byte("post-cancel\n"), uint32(nfsserver.Unstable), uid, gid); st != nfs.NFSStatusOk {
		t.Fatalf("expected write on viewA to succeed after barrier cancellation cleared gate, got %v", st)
	}
	recRetry, relRetry, err := adp.CheckpointBarrier(t.Context(), viewA)
	if err != nil || !recRetry.OperationsDrained {
		t.Fatalf("expected retry CheckpointBarrier on viewA to succeed, got %v", err)
	}
	_ = relRetry()
	if _, err := adp.Release(t.Context(), viewA); err != nil {
		t.Fatalf("Release viewA: %v", err)
	}
	if srv.IsAlive() {
		t.Fatal("server remained alive after releasing its last view")
	}
	if handshake, ok := srv.LastMountHandshake(exportPath); ok {
		t.Fatalf("released export retained a handshake: %+v", handshake)
	}
}

func verifySharedServerPerViewIsolation(
	t *testing.T, tmp, trunkDir string, adp *nfsdarwin.Adapter, srv *nfsserver.Server,
	viewA string, uid, gid uint32, writeEntered <-chan string, releaseHeldWrite chan struct{},
) {
	t.Helper()
	const viewB = "view-shared-B"
	coreB, err := layeredfs.New(layeredfs.Config{
		ViewID: viewB, BackingDir: filepath.Join(tmp, "backing-B"),
		Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: trunkDir, IsPrimary: true}},
	})
	if err != nil {
		t.Fatalf("layeredfs.New coreB: %v", err)
	}
	t.Cleanup(func() { _ = coreB.ReleaseView() })
	nfsserver.BindViewCore(srv, viewB, coreB, false)
	capB, err := srv.RegisterStagedExportWithUID(viewB, "primary", "tok-view-b", uid, gid)
	if err != nil {
		t.Fatalf("register export for viewB: %v", err)
	}

	connB, rootFHB := mountTestNFSConn(t, srv, capB.ExportPath, uid, gid)
	defer func() { _ = connB.Close() }()
	fileFHB := lookupTestNFSFile(t, connB, rootFHB, "shared.txt", uid, gid)

	writeDoneB := make(chan nfs.NFSStatus, 1)
	go func() {
		writeDoneB <- sendTestNFSWrite(t, connB, fileFHB, 0, []byte("held-on-B\n"), uint32(nfsserver.Unstable), uid, gid)
	}()
	if gotView := <-writeEntered; gotView != viewB {
		t.Fatalf("expected held write on %s, got %s", viewB, gotView)
	}

	recA, relA, err := adp.CheckpointBarrier(t.Context(), viewA)
	if err != nil || !recA.OperationsDrained {
		t.Fatalf("expected CheckpointBarrier on viewA to succeed while viewB write is in flight, got rec=%+v err=%v", recA, err)
	}
	_ = relA()
	close(releaseHeldWrite)
	if st := <-writeDoneB; st != nfs.NFSStatusOk {
		t.Fatalf("expected held write on viewB to finish with NFSStatusOk, got %v", st)
	}
	srv.ReleaseExport(viewB)
}
