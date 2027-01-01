package checkpoint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

type virtual2MLower struct {
	total int
}

func (v *virtual2MLower) Lstat(rel string) (layeredfs.LowerEntry, error) {
	if rel == "." || rel == "dir" {
		return layeredfs.LowerEntry{
			Kind:    layeredfs.EntryDirectory,
			Mode:    fs.ModeDir | 0o755,
			ModTime: time.Unix(1700000000, 0),
			Dev:     1,
			Ino:     1,
		}, nil
	}
	var idx int
	if _, err := fmt.Sscanf(rel, "dir/file_%07d.txt", &idx); err == nil && idx >= 0 && idx < v.total {
		s := fmt.Sprintf("lower-line-1-%07d\nlower-line-2\n", idx)
		return layeredfs.LowerEntry{
			Kind:      layeredfs.EntryRegular,
			Mode:      0o644,
			Size:      int64(len(s)),
			ModTime:   time.Unix(1700000000, 0),
			Dev:       1,
			Ino:       uint64(100 + idx),
			CtimeSec:  1700000000,
			CtimeNsec: 0,
		}, nil
	}
	return layeredfs.LowerEntry{}, fs.ErrNotExist
}

func (v *virtual2MLower) ReadDir(_ string) ([]layeredfs.LowerDirEntry, error) {
	return nil, errors.New("unexpected lower directory walk")
}

func (v *virtual2MLower) OpenRead(rel string) (layeredfs.ReadSeekCloser, layeredfs.LowerEntry, error) {
	le, err := v.Lstat(rel)
	if err != nil {
		return nil, layeredfs.LowerEntry{}, err
	}
	var idx int
	_, _ = fmt.Sscanf(rel, "dir/file_%07d.txt", &idx)
	s := []byte(fmt.Sprintf("lower-line-1-%07d\nlower-line-2\n", idx))
	return &bytesReaderCloser{Reader: bytes.NewReader(s)}, le, nil
}

func (v *virtual2MLower) Readlink(_ string) (string, error)             { return "", fs.ErrInvalid }
func (v *virtual2MLower) ListXattr(_ string) (map[string][]byte, error) { return nil, nil }

type bytesReaderCloser struct{ *bytes.Reader }

func (b *bytesReaderCloser) Close() error { return nil }

func TestCheckpointScale2MLowerAndParentLayer(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	backing := filepath.Join(tmp, "backing")
	storeDir := filepath.Join(tmp, "store")
	testutil.FailErr(t, "mkdir backing", os.MkdirAll(backing, 0o700))

	core, err := layeredfs.New(layeredfs.Config{
		ViewID:     "view-2m",
		BackingDir: backing,
		Roots:      []layeredfs.RootSpec{{ID: "primary", Label: "primary", IsPrimary: true}},
	})
	testutil.FailErr(t, "New Core", err)
	defer func() { _ = core.ReleaseView() }()

	testutil.FailErr(t, "RegisterLowerProvider", core.RegisterLowerProvider("primary", &virtual2MLower{total: 2_000_000}))

	target := layeredfs.QualifiedPath{RootID: "primary", Rel: "dir/file_0500000.txt"}
	_, err = core.WriteFile(target, []byte("worker-modified-1-in-2M\n"), 0o644)
	testutil.FailErr(t, "WriteFile 1 in 2M", err)

	store, err := NewStore(storeDir)
	testutil.FailErr(t, "NewStore", err)

	pub, err := NewPublisher(PublisherConfig{
		Core:             core,
		Store:            store,
		WorkerID:         "worker-1",
		TaskID:           "task-1663",
		ProjectID:        "proj-1",
		SourceGeneration: "gen-1",
		SelectedRoots:    []layeredfs.RootSpec{{ID: "primary", Label: "primary", IsPrimary: true}},
	})
	testutil.FailErr(t, "NewPublisher", err)

	before := core.Stats()
	res, err := pub.Publish(context.Background(), PublishRequest{
		CheckpointID: "chk-scale-1",
		Trigger:      TriggerExplicitCapture,
		CommandID:    "cmd-1",
	})
	testutil.FailErr(t, "Publish 1 change in 2M", err)

	stats := core.Stats()
	if stats.LowerDirReads != before.LowerDirReads || stats.LowerLookups != before.LowerLookups {
		t.Fatalf("expected 0 lower dir reads and 0 lower lookups during checkpoint publication, got DirReads=%d Lookups=%d",
			stats.LowerDirReads-before.LowerDirReads, stats.LowerLookups-before.LowerLookups)
	}
	if len(res.Manifest.Entries) != 1 || res.Manifest.ResourceAccounting.ChangedFiles != 1 {
		t.Fatalf("expected exactly 1 changed entry, got %+v", res.Manifest)
	}

	// Mount published checkpoint as read-only ParentLayer in a stacked child view.
	parentLayer, err := store.OpenParentLayer("chk-scale-1")
	testutil.FailErr(t, "OpenParentLayer", err)

	childBacking := filepath.Join(tmp, "child-backing")
	testutil.FailErr(t, "mkdir child-backing", os.MkdirAll(childBacking, 0o700))
	childCore, err := layeredfs.New(layeredfs.Config{
		ViewID:       "view-child",
		BackingDir:   childBacking,
		Roots:        []layeredfs.RootSpec{{ID: "primary", Label: "primary", IsPrimary: true}},
		ParentLayers: []layeredfs.ParentLayer{parentLayer},
	})
	testutil.FailErr(t, "New child Core", err)
	defer func() { _ = childCore.ReleaseView() }()

	gotFromParent, err := childCore.ReadFile(target)
	testutil.FailErr(t, "ReadFile from CheckpointParentLayer", err)
	if string(gotFromParent) != "worker-modified-1-in-2M\n" {
		t.Fatalf("unexpected parent layer content: %q", string(gotFromParent))
	}
}

func TestPublicationFaultInjectionAndLimits(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	trunk := filepath.Join(tmp, "trunk")
	backing := filepath.Join(tmp, "backing")
	storeDir := filepath.Join(tmp, "store")
	for _, d := range []string{trunk, backing} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(d, 0o755))
	}
	testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(trunk, "a.txt"), []byte("seed-a"), 0o644))

	core, err := layeredfs.New(layeredfs.Config{
		ViewID:     "view-fault",
		BackingDir: backing,
		Roots:      []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: trunk, IsPrimary: true}},
	})
	testutil.FailErr(t, "New Core", err)
	defer func() { _ = core.ReleaseView() }()

	store, err := NewStore(storeDir)
	testutil.FailErr(t, "NewStore", err)

	pub, err := NewPublisher(PublisherConfig{
		Core:             core,
		Store:            store,
		WorkerID:         "w-fault",
		TaskID:           "t-fault",
		ProjectID:        "p-fault",
		SourceGeneration: "gen-1",
	})
	testutil.FailErr(t, "NewPublisher", err)

	qp := func(rel string) layeredfs.QualifiedPath {
		return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
	}

	_, err = core.WriteFile(qp("a.txt"), []byte("v1-published"), 0o644)
	testutil.FailErr(t, "write v1", err)
	_, err = pub.Publish(context.Background(), PublishRequest{
		CheckpointID: "chk-1",
		Trigger:      TriggerExplicitCapture,
	})
	testutil.FailErr(t, "Publish chk-1", err)

	_, err = core.WriteFile(qp("a.txt"), []byte("v2-pending"), 0o644)
	testutil.FailErr(t, "write v2", err)

	const gitExport FaultStage = "git_export"
	stages := []FaultStage{
		gitExport,
		FaultAfterBarrier,
		FaultAfterBlobWrite,
		FaultBeforeManifestSync,
		FaultOnRetentionCommit,
	}
	for _, stage := range stages {
		id := "chk-2-failed-" + string(stage)
		_, fErr := pub.Publish(context.Background(), PublishRequest{
			CheckpointID: id,
			Trigger:      TriggerExplicitCapture,
			HoldGit: func(context.Context, []layeredfs.ChangeEntry) (func(context.Context, bool) (PrivateGitSnapshot, error), error) {
				return func(_ context.Context, keep bool) (PrivateGitSnapshot, error) {
					if !keep {
						return PrivateGitSnapshot{}, nil
					}
					objects := CheckpointGitObjectsDir(store.RootDir(), id, "")
					testutil.FailErr(t, "export objects", os.MkdirAll(objects, 0o700))
					testutil.FailErr(t, "export objects", os.WriteFile(filepath.Join(objects, "part"), []byte("part"), 0o600))
					if stage == gitExport {
						return PrivateGitSnapshot{}, errors.New("injected fault in the export")
					}
					return PrivateGitSnapshot{}, nil
				}, nil
			},
			FaultInjector: func(s FaultStage) error {
				if s == stage {
					return fmt.Errorf("injected fault at %s", stage)
				}
				return nil
			},
		})
		if fErr == nil {
			t.Fatalf("expected failure at stage %s", stage)
		}
		for _, left := range []string{filepath.Join(store.checkpointsDir, id), filepath.Join(store.retentionDir, id+".json")} {
			if _, err := os.Lstat(left); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a failure at %s left %s: %v", stage, left, err)
			}
		}
		if stage == FaultOnRetentionCommit && !errors.Is(fErr, ErrRetentionFailed) {
			t.Fatalf("expected ErrRetentionFailed on retention fault, got %v", fErr)
		}
		latest, lErr := store.LatestCheckpointID()
		testutil.FailErr(t, "LatestCheckpointID", lErr)
		if latest != "chk-1" {
			t.Fatalf("expected latest checkpoint to remain chk-1 after %s fault, got %q", stage, latest)
		}
		if _, mErr := store.LoadManifest("chk-2-failed-" + string(stage)); !errors.Is(mErr, ErrCheckpointNotFound) {
			t.Fatalf("expected partial checkpoint to be absent at stage %s, got %v", stage, mErr)
		}
	}

	// Verify overlay byte limit refusal (simulating budget/disk-full boundary).
	pub.cfg.MaxCheckpointBytes = 4
	if _, err := pub.Publish(context.Background(), PublishRequest{CheckpointID: "chk-over-bytes"}); !errors.Is(err, ErrOverlayByteLimitExceeded) {
		t.Fatalf("expected ErrOverlayByteLimitExceeded, got %v", err)
	}
	pub.cfg.MaxCheckpointBytes = 0

	// Working data is preserved and barrier was released on every failure path; next publish succeeds.
	_, err = pub.Publish(context.Background(), PublishRequest{
		CheckpointID: "chk-2",
		Trigger:      TriggerWorkerCompletion,
	})
	testutil.FailErr(t, "Publish chk-2 after faults", err)
	gotV2, err := store.ReadEntryContent("chk-2", qp("a.txt"))
	testutil.FailErr(t, "ReadEntryContent chk-2", err)
	if string(gotV2) != "v2-pending" {
		t.Fatalf("unexpected chk-2 content: %q", string(gotV2))
	}
}

func TestHeldWritableHandleAndCoalescing(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	trunk := filepath.Join(tmp, "trunk")
	backing := filepath.Join(tmp, "backing")
	storeDir := filepath.Join(tmp, "store")
	for _, d := range []string{trunk, backing} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(d, 0o755))
	}
	testutil.FailErr(t, "seed live.txt", os.WriteFile(filepath.Join(trunk, "live.txt"), []byte("initial"), 0o644))

	core, err := layeredfs.New(layeredfs.Config{
		ViewID:     "view-held",
		BackingDir: backing,
		Roots:      []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: trunk, IsPrimary: true}},
	})
	testutil.FailErr(t, "New Core", err)
	defer func() { _ = core.ReleaseView() }()

	store, err := NewStore(storeDir)
	testutil.FailErr(t, "NewStore", err)

	pub, err := NewPublisher(PublisherConfig{
		Core:             core,
		Store:            store,
		WorkerID:         "w-held",
		TaskID:           "t-held",
		ProjectID:        "p-held",
		SourceGeneration: "gen-1",
	})
	testutil.FailErr(t, "NewPublisher", err)

	qp := layeredfs.QualifiedPath{RootID: "primary", Rel: "live.txt"}
	hid, _, err := core.Open(qp, layeredfs.OpenReadWrite|layeredfs.OpenTruncate, 0o644)
	testutil.FailErr(t, "Open O_RDWR", err)
	defer func() { _ = core.CloseHandle(hid) }()

	_, err = core.WriteHandle(hid, []byte("checkpointed-from-mapped-and-fd"), 0)
	testutil.FailErr(t, "write through the held handle", err)

	// Launch concurrent Publish requests to verify coalescing and trigger attribution.
	var wg sync.WaitGroup
	results := make([]PublishResult, 3)
	triggers := []TriggerKind{TriggerExplicitCapture, TriggerWorkerCompletion, TriggerExplicitCapture}
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r, pErr := pub.Publish(context.Background(), PublishRequest{
				Trigger:   triggers[idx],
				CommandID: fmt.Sprintf("cmd-%d", idx),
			})
			testutil.FailErr(t, "concurrent Publish", pErr)
			results[idx] = r
		}(i)
	}
	wg.Wait()

	// Verify every caller received a valid published checkpoint, coalescing counts cover all 3
	// callers, and every caller's CommandID is attributed in the published manifests.
	byID := make(map[string]PublishResult)
	seenCommands := make(map[string]bool)
	for i, r := range results {
		if r.Manifest.CheckpointID == "" {
			t.Fatalf("caller %d received empty CheckpointID", i)
		}
		if r.CoalescedCount < 1 {
			t.Fatalf("caller %d received CoalescedCount=%d, want >= 1", i, r.CoalescedCount)
		}
		if prev, ok := byID[r.Manifest.CheckpointID]; ok {
			if prev.CoalescedCount != r.CoalescedCount {
				t.Fatalf("caller %d CoalescedCount=%d != previous %d for %s", i, r.CoalescedCount, prev.CoalescedCount, r.Manifest.CheckpointID)
			}
		} else {
			byID[r.Manifest.CheckpointID] = r
			for _, trig := range r.Manifest.CoalescedTriggers {
				seenCommands[trig.CommandID] = true
			}
		}
	}
	totalCoalesced := 0
	for _, r := range byID {
		totalCoalesced += r.CoalescedCount
	}
	if totalCoalesced != len(results) {
		t.Fatalf("sum of CoalescedCount across distinct checkpoints = %d, want %d", totalCoalesced, len(results))
	}
	for i := 0; i < len(results); i++ {
		cmdID := fmt.Sprintf("cmd-%d", i)
		if !seenCommands[cmdID] {
			t.Fatalf("missing trigger attribution for %s across published checkpoints", cmdID)
		}
	}

	// The held handle writes again once the worker continues.
	_, err = core.WriteHandle(hid, []byte("OVERWRITTEN-VIA-HELD-FD-AFTER!!"), 0)
	testutil.FailErr(t, "WriteHandle after continuation", err)

	for chkID := range byID {
		gotPublished, err := store.ReadEntryContent(chkID, qp)
		testutil.FailErr(t, "ReadEntryContent after post-continuation write", err)
		if string(gotPublished) != "checkpointed-from-mapped-and-fd" {
			t.Fatalf("published checkpoint %s was corrupted by post-continuation write: %q", chkID, string(gotPublished))
		}
	}
}

func TestPublishRefusesExpiredBarrier(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(root, "a.txt"), []byte("seed"), 0o644))

	core, err := layeredfs.New(layeredfs.Config{
		ViewID:           "v-expired-barrier",
		BackingDir:       filepath.Join(t.TempDir(), "backing"),
		Roots:            []layeredfs.RootSpec{{ID: "primary", TrunkPath: root, IsPrimary: true}},
		BarrierHoldBound: 40 * time.Millisecond,
	})
	testutil.FailErr(t, "layeredfs.New", err)
	defer func() { _ = core.ReleaseView() }()

	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "a.txt"}, []byte("before-expiry"), 0o644)
	testutil.FailErr(t, "WriteFile a.txt", err)

	store, err := NewStore(filepath.Join(t.TempDir(), "store"))
	testutil.FailErr(t, "NewStore", err)

	pub, err := NewPublisher(PublisherConfig{
		Core:             core,
		Store:            store,
		WorkerID:         "w-exp",
		TaskID:           "t-exp",
		ProjectID:        "p-exp",
		SourceGeneration: "gen-1",
		Callbacks: BarrierCallbacks{
			FaultInjector: func(stage FaultStage) error {
				if stage != FaultAfterBarrier {
					return nil
				}
				// Wait until the barrier hold bound expires and admits a concurrent write.
				testutil.WaitFor(t, "barrier expiry admits concurrent write", func() bool {
					_, wErr := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "b.txt"}, []byte("mutated-after-expiry"), 0o644)
					return wErr == nil
				})
				return nil
			},
		},
	})
	testutil.FailErr(t, "NewPublisher", err)

	_, err = pub.Publish(t.Context(), PublishRequest{
		CheckpointID: "chk-expired",
		Trigger:      TriggerExplicitCapture,
	})
	if !errors.Is(err, layeredfs.ErrBarrierExpired) {
		t.Fatalf("Publish err = %v, want layeredfs.ErrBarrierExpired", err)
	}
	if latest, lErr := store.LatestCheckpointID(); lErr == nil && latest != "" {
		t.Fatalf("expected no published latest checkpoint after barrier expiry, got %q", latest)
	}
}

// A worker with many changes writes on while their copies are flushed, however slow the disk is. The
// checkpoint holds what the view held before.
func TestPublishLetsTheWorkerWriteWhileItFlushes(t *testing.T) {
	t.Parallel()
	core, err := layeredfs.New(layeredfs.Config{
		ViewID:     "v-flush",
		BackingDir: filepath.Join(t.TempDir(), "backing"),
		Roots:      []layeredfs.RootSpec{{ID: "primary", TrunkPath: t.TempDir(), IsPrimary: true}},
	})
	testutil.FailErr(t, "layeredfs.New", err)
	defer func() { _ = core.ReleaseView() }()
	path := layeredfs.QualifiedPath{RootID: "primary", Rel: "a.txt"}
	_, err = core.WriteFile(path, []byte("captured"), 0o644)
	testutil.FailErr(t, "write", err)
	store, err := NewStore(filepath.Join(t.TempDir(), "store"))
	testutil.FailErr(t, "NewStore", err)
	pub, err := NewPublisher(PublisherConfig{
		Core: core, Store: store, WorkerID: "w", TaskID: "t", ProjectID: "p", SourceGeneration: "gen-1",
		Callbacks: BarrierCallbacks{AcquireAdapterBarrier: func(ctx context.Context) (layeredfs.BarrierToken, func() error, error) {
			// An adapter stops the worker's writes here.
			if core.Stats().Flushes == 0 {
				t.Error("the worker's file was not flushed before its writes were stopped")
			}
			token, err := core.BeginCheckpointBarrier(ctx)
			return token, func() error { return core.EndCheckpointBarrier(token) }, err
		}},
	})
	testutil.FailErr(t, "NewPublisher", err)

	res, err := pub.Publish(t.Context(), PublishRequest{
		CheckpointID: "chk",
		FaultInjector: func(stage FaultStage) error {
			if stage != FaultBeforeManifestSync {
				return nil
			}
			_, err := core.WriteFile(path, []byte("written meanwhile"), 0o644)
			return err
		},
	})
	testutil.FailErr(t, "publish", err)
	got, err := store.ReadEntryContent(res.Manifest.CheckpointID, path)
	testutil.FailErr(t, "read checkpoint", err)
	if string(got) != "captured" {
		t.Fatalf("checkpoint holds %q", got)
	}
}

func TestPublishDoesNotCoalesceDistinctIdentityOrDigest(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(root, "a.txt"), []byte("v1"), 0o644))

	core, err := layeredfs.New(layeredfs.Config{
		ViewID:     "v-distinct-batch",
		BackingDir: filepath.Join(t.TempDir(), "backing"),
		Roots:      []layeredfs.RootSpec{{ID: "primary", TrunkPath: root, IsPrimary: true}},
	})
	testutil.FailErr(t, "layeredfs.New", err)
	defer func() { _ = core.ReleaseView() }()

	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "a.txt"}, []byte("v2"), 0o644)
	testutil.FailErr(t, "WriteFile a.txt", err)

	store, err := NewStore(filepath.Join(t.TempDir(), "store"))
	testutil.FailErr(t, "NewStore", err)

	pub, err := NewPublisher(PublisherConfig{
		Core:             core,
		Store:            store,
		WorkerID:         "w-distinct",
		TaskID:           "t-distinct",
		ProjectID:        "p-distinct",
		SourceGeneration: "gen-1",
	})
	testutil.FailErr(t, "NewPublisher", err)

	entered := make(chan struct{})
	release := make(chan struct{})
	var initRes PublishResult
	var initErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		initRes, initErr = pub.Publish(t.Context(), PublishRequest{
			CheckpointID: "chk-init",
			Trigger:      TriggerExplicitCapture,
			FaultInjector: func(stage FaultStage) error {
				if stage == FaultAfterBarrier {
					close(entered)
					<-release
				}
				return nil
			},
		})
	}()

	testutil.AwaitClosed(t, "initial publish entered barrier", entered)

	type reqOutcome struct {
		res PublishResult
		err error
	}
	reqs := []PublishRequest{
		{CheckpointID: "chk-a", Trigger: TriggerExplicitCapture, CommandID: "cmd-a"},
		{CheckpointID: "chk-b", Trigger: TriggerExplicitCapture, CommandID: "cmd-b"},
		{
			CheckpointID:  "chk-bad-digest",
			ContentDigest: "sha256:0000000000000000000000000000000000000000000000000000000000000000",
			Trigger:       TriggerExplicitCapture,
			CommandID:     "cmd-bad",
		},
	}
	outcomes := make([]reqOutcome, len(reqs))
	for i, req := range reqs {
		wg.Add(1)
		go func(idx int, r PublishRequest) {
			defer wg.Done()
			res, pErr := pub.Publish(t.Context(), r)
			outcomes[idx] = reqOutcome{res: res, err: pErr}
		}(i, req)
	}

	testutil.WaitFor(t, "all 3 distinct publish requests queued", func() bool {
		pub.mu.Lock()
		defer pub.mu.Unlock()
		return len(pub.queue) == len(reqs)
	})
	close(release)
	wg.Wait()

	testutil.FailErr(t, "initial publish", initErr)
	if initRes.Manifest.CheckpointID != "chk-init" {
		t.Fatalf("init CheckpointID = %q, want chk-init", initRes.Manifest.CheckpointID)
	}
	testutil.FailErr(t, "publish chk-a", outcomes[0].err)
	if outcomes[0].res.Manifest.CheckpointID != "chk-a" || outcomes[0].res.CoalescedCount != 1 {
		t.Fatalf("chk-a outcome = %+v, want CheckpointID=chk-a CoalescedCount=1", outcomes[0].res)
	}
	testutil.FailErr(t, "publish chk-b", outcomes[1].err)
	if outcomes[1].res.Manifest.CheckpointID != "chk-b" || outcomes[1].res.CoalescedCount != 1 {
		t.Fatalf("chk-b outcome = %+v, want CheckpointID=chk-b CoalescedCount=1", outcomes[1].res)
	}
	if !errors.Is(outcomes[2].err, ErrContentChanged) {
		t.Fatalf("chk-bad-digest err = %v, want ErrContentChanged", outcomes[2].err)
	}
}
