package scratchexport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
)

type memoryOutcomeStore struct {
	mu      sync.Mutex
	failErr error
	records map[string]ExportOutcome
	writes  int
}

func newMemoryOutcomeStore() *memoryOutcomeStore {
	return &memoryOutcomeStore{records: make(map[string]ExportOutcome)}
}

func (s *memoryOutcomeStore) RecordExportOutcome(_ context.Context, sessionID, invocationID string, outcome ExportOutcome) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes++
	if s.failErr != nil {
		return s.failErr
	}
	s.records[sessionID+"\x00"+invocationID] = outcome
	return nil
}

func (s *memoryOutcomeStore) LookupExportOutcome(_ context.Context, sessionID, invocationID string) (ExportOutcome, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out, ok := s.records[sessionID+"\x00"+invocationID]
	return out, ok, nil
}

func (s *memoryOutcomeStore) setFail(err error) {
	s.mu.Lock()
	s.failErr = err
	s.mu.Unlock()
}

func TestPublisherEndToEndHostMetaAuthorityAndPreflight(t *testing.T) {
	scratchRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	testutil.FailErr(t, "mkdir reports", os.Mkdir(filepath.Join(scratchRoot, "reports"), 0o700))

	quota := NewSessionQuota(1024)
	outcomes := newMemoryOutcomeStore()
	pub := &Publisher{Quota: quota, Outcomes: outcomes}

	// HostMetaRoot inside writable ScratchRoot must be refused.
	if _, err := pub.Publish(context.Background(), PublishRequest{
		SessionID:    "sess-1",
		InvocationID: "inv-bad-meta",
		ScratchRoot:  scratchRoot,
		HostMetaRoot: filepath.Join(scratchRoot, ".meta"),
		Destination:  "reports/out.txt",
		Frame: func(limit int64) (FramedPayload, error) {
			return FrameText([]byte("x"), limit, false, nil)
		},
	}); !errors.Is(err, ErrHostMetaUnavailable) {
		t.Fatalf("meta inside scratch err = %v, want ErrHostMetaUnavailable", err)
	}

	// Known-invalid destination must fail BEFORE invoking Frame (consuming/effectful producer).
	producerCalled := false
	_, err := pub.Publish(context.Background(), PublishRequest{
		SessionID:    "sess-1",
		InvocationID: "inv-bad",
		ScratchRoot:  scratchRoot,
		HostMetaRoot: hostMetaRoot,
		Destination:  "missing-dir/out.json",
		Frame: func(limit int64) (FramedPayload, error) {
			producerCalled = true
			return FrameText([]byte("should not run"), limit, false, nil)
		},
	})
	if !errors.Is(err, ErrParentMissing) {
		t.Fatalf("invalid destination err = %v, want ErrParentMissing", err)
	}
	if producerCalled {
		t.Fatalf("producer Frame callback ran despite known-invalid destination")
	}

	// Valid publish with mixed-origin provenance.
	rowIdx0 := 0
	rowIdx1 := 1
	rows := []json.RawMessage{
		json.RawMessage(`{"kind":"local","path":"main.go"}`),
		json.RawMessage(`{"kind":"web","url":"https://example.test/doc"}`),
	}
	receipt, err := pub.Publish(context.Background(), PublishRequest{
		SessionID:              "sess-1",
		InvocationID:           "inv-1",
		ScratchRoot:            scratchRoot,
		HostMetaRoot:           hostMetaRoot,
		Destination:            "reports/mixed.jsonl",
		ConfiguredSpillCeiling: 512,
		Origin: OriginInput{
			Custody:           CustodyMixed,
			SourceHandle:      "recall#4",
			SourceTool:        "command_output",
			ExactMappingValid: true,
			Ranges: []RangeProvenance{
				{RecordIndex: &rowIdx0, SourceHandle: "read#1", SourcePath: "main.go", Custody: CustodyLocal, ExactMapping: true},
				{RecordIndex: &rowIdx1, SourceHandle: "fetch_url#2", SourceURL: "https://example.test/doc", Custody: CustodyExternal, ExactMapping: true},
			},
		},
		Frame: func(limit int64) (FramedPayload, error) {
			return FrameJSONL(rows, limit, false, nil)
		},
	})
	testutil.FailErr(t, "Publish reports/mixed.jsonl", err)

	if receipt.SavedPath != "@scratch/reports/mixed.jsonl" || receipt.Format != FormatJSONL || !receipt.Complete {
		t.Fatalf("unexpected receipt: %+v", receipt)
	}
	if receipt.Rows == nil || *receipt.Rows != 2 || receipt.Bytes == 0 || receipt.SHA256 == "" {
		t.Fatalf("incomplete receipt counts/digest: %+v", receipt)
	}
	if quota.Used("sess-1") != receipt.Bytes || quota.Reserved("sess-1") != 0 {
		t.Fatalf("quota accounting mismatch: used=%d reserved=%d want %d/0", quota.Used("sess-1"), quota.Reserved("sess-1"), receipt.Bytes)
	}

	// Verify provenance is bound to session, file version, and digest under host authority.
	assess, err := pub.Provenance.Inspect(hostMetaRoot, scratchRoot, "sess-1", "reports/mixed.jsonl", true)
	testutil.FailErr(t, "Inspect published file", err)
	if !assess.Found || assess.Mutated || !assess.ExactMappingValid || !assess.ExternalUntrusted || assess.Custody != CustodyMixed {
		t.Fatalf("unexpected custody assessment: %+v", assess)
	}
	if !slices.Equal(assess.SourceURLs, []string{"https://example.test/doc"}) {
		t.Fatalf("source URLs = %v, want [https://example.test/doc]", assess.SourceURLs)
	}

	// Cross-session lookup is refused.
	if _, err := pub.Provenance.Inspect(hostMetaRoot, scratchRoot, "sess-other", "reports/mixed.jsonl", true); !errors.Is(err, ErrSessionMismatch) {
		t.Fatalf("cross-session inspect err = %v, want ErrSessionMismatch", err)
	}

	// Editing the scratch copy invalidates exact mappings while preserving conservative external custody.
	absFile := filepath.Join(scratchRoot, "reports", "mixed.jsonl")
	testutil.FailErr(t, "tamper scratch copy", os.WriteFile(absFile, []byte("{\"edited\":true}\n"), 0o600))
	edited, err := pub.Provenance.Inspect(hostMetaRoot, scratchRoot, "sess-1", "reports/mixed.jsonl", true)
	testutil.FailErr(t, "Inspect edited file", err)
	if !edited.Found || !edited.Mutated || edited.ExactMappingValid || !edited.ExternalUntrusted {
		t.Fatalf("edited file custody must invalidate exact mapping and keep external custody: %+v", edited)
	}

	// DeriveFromCopy preserves exact mapping only on exact byte match.
	exactCopy := DeriveFromCopy(assess.Record, "reports/copy-exact.jsonl", true, assess.Record.FileVersion, assess.Record.SHA256, assess.Record.Bytes)
	if !exactCopy.ExactMappingValid || !exactCopy.ExternalUntrusted {
		t.Fatalf("exact copy should retain exact mapping and external custody: %+v", exactCopy)
	}
	transformed := DeriveFromCopy(assess.Record, "reports/transformed.jsonl", false, assess.Record.FileVersion, "0000", 12)
	if transformed.ExactMappingValid || !transformed.ExternalUntrusted || transformed.Custody != CustodyMixed {
		t.Fatalf("transformed copy must invalidate exact mapping and keep conservative external custody: %+v", transformed)
	}
}

func TestPublisherConcurrentSameDestinationNeverClobbers(t *testing.T) {
	scratchRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	quota := NewSessionQuota(4096)
	pub := &Publisher{Quota: quota}

	const racers = 6
	var (
		wg    sync.WaitGroup
		start = make(chan struct{})
		wins  atomic.Int32
		fails atomic.Int32
	)
	for i := range racers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, err := pub.Publish(context.Background(), PublishRequest{
				SessionID:    "sess-race",
				InvocationID: "inv-" + string(rune('a'+idx)),
				ScratchRoot:  scratchRoot,
				HostMetaRoot: hostMetaRoot,
				Destination:  "shared.txt",
				Frame: func(limit int64) (FramedPayload, error) {
					return FrameText([]byte("same-bytes"), limit, false, nil)
				},
			})
			if err == nil {
				wins.Add(1)
			} else if errors.Is(err, ErrDestinationExists) {
				fails.Add(1)
			} else {
				t.Errorf("unexpected race error: %v", err)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if wins.Load() != 1 || fails.Load() != racers-1 {
		t.Fatalf("concurrent publish wins=%d fails=%d, want 1 and %d", wins.Load(), fails.Load(), racers-1)
	}
	if quota.Used("sess-race") != int64(len("same-bytes")) || quota.Reserved("sess-race") != 0 {
		t.Fatalf("quota leaked after race: used=%d reserved=%d", quota.Used("sess-race"), quota.Reserved("sess-race"))
	}
}

func TestPublisherOutcomePersistenceFaultRecoveryAndReplay(t *testing.T) {
	ctx := context.Background()
	scratchRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	quota := NewSessionQuota(1024)
	outcomes := newMemoryOutcomeStore()
	outcomes.setFail(errors.New("sqlite busy"))
	pub := &Publisher{Quota: quota, Outcomes: outcomes}

	var producerCalls atomic.Int32
	req := PublishRequest{
		SessionID:    "sess-out",
		InvocationID: "inv-out-1",
		ScratchRoot:  scratchRoot,
		HostMetaRoot: hostMetaRoot,
		Destination:  "result.txt",
		Origin:       OriginInput{Custody: CustodyExternal, SourceURLs: []string{"https://example.test/x"}, ExactMappingValid: true},
		Frame: func(limit int64) (FramedPayload, error) {
			producerCalls.Add(1)
			return FrameText([]byte("important-data"), limit, false, nil)
		},
	}

	// Publish must NOT silently discard outcome persistence errors and must keep intent durable.
	receipt, err := pub.Publish(ctx, req)
	if !errors.Is(err, ErrOutcomePersistence) {
		t.Fatalf("outcome persistence failure err = %v, want ErrOutcomePersistence", err)
	}
	if receipt.SavedPath != "@scratch/result.txt" || receipt.Bytes != int64(len("important-data")) {
		t.Fatalf("expected valid receipt preserved alongside outcome error: %+v", receipt)
	}
	if quota.Used("sess-out") != receipt.Bytes {
		t.Fatalf("quota used = %d, want %d", quota.Used("sess-out"), receipt.Bytes)
	}

	// Delete the working copy before recovery: recovery must reconcile the outcome
	// WITHOUT recreating the missing working copy and WITHOUT double-charging quota.
	testutil.FailErr(t, "delete working copy", os.Remove(filepath.Join(scratchRoot, "result.txt")))
	outcomes.setFail(nil)

	rep, err := pub.Recover(ctx, hostMetaRoot, scratchRoot, "sess-out")
	testutil.FailErr(t, "Recover after outcome persistence failure", err)
	if !slices.Equal(rep.ReconciledOutcomes, []string{"inv-out-1"}) {
		t.Fatalf("expected inv-out-1 reconciled, got %+v", rep)
	}
	if _, statErr := os.Lstat(filepath.Join(scratchRoot, "result.txt")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("recovery must not recreate missing working copy: %v", statErr)
	}
	if quota.Used("sess-out") != receipt.Bytes {
		t.Fatalf("quota double-charged on recovery: used=%d, want %d", quota.Used("sess-out"), receipt.Bytes)
	}

	// Replay of the same occurrence returns the recorded receipt WITHOUT repeating
	// the producer and WITHOUT recreating the missing working copy.
	replayed, err := pub.Publish(ctx, req)
	testutil.FailErr(t, "Replay same occurrence", err)
	if replayed.SHA256 != receipt.SHA256 || producerCalls.Load() != 1 {
		t.Fatalf("replay mismatch: sha=%q want %q, producerCalls=%d want 1", replayed.SHA256, receipt.SHA256, producerCalls.Load())
	}
	if _, statErr := os.Lstat(filepath.Join(scratchRoot, "result.txt")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("replay must not recreate missing working copy: %v", statErr)
	}
}

//nolint:funlen // Crash-recovery matrix across first-visibility custody boundaries.
func TestPublisherFirstVisibilityCustodyAndCrashRecoveryMatrix(t *testing.T) {
	ctx := context.Background()

	t.Run("first visibility after_rename enforces custody before recovery and settles quota once across restart", func(t *testing.T) {
		scratchRoot := t.TempDir()
		hostMetaRoot := t.TempDir()
		quota := NewSessionQuota(1024)
		pub := &Publisher{
			Quota: quota,
			faultHook: func(stage string) error {
				if stage == "after_rename" {
					return errors.New("simulated crash right after rename")
				}
				return nil
			},
		}
		_, err := pub.Publish(ctx, PublishRequest{
			SessionID:    "sess-vis",
			InvocationID: "inv-vis-1",
			ScratchRoot:  scratchRoot,
			HostMetaRoot: hostMetaRoot,
			Destination:  "visible.txt",
			Origin: OriginInput{
				Custody:           CustodyExternal,
				SourceURLs:        []string{"https://example.test/vis"},
				ExactMappingValid: true,
			},
			Frame: func(limit int64) (FramedPayload, error) {
				return FrameText([]byte("external-bytes"), limit, false, nil)
			},
		})
		if err == nil {
			t.Fatalf("expected simulated crash error")
		}

		// BEFORE Recover runs, Inspect MUST enforce custody at first visibility!
		firstVis, err := pub.Provenance.Inspect(hostMetaRoot, scratchRoot, "sess-vis", "visible.txt", true)
		testutil.FailErr(t, "Inspect at first visibility after_rename", err)
		if !firstVis.Found || !firstVis.PendingIntent || firstVis.Mutated || !firstVis.ExternalUntrusted || !firstVis.ExactMappingValid {
			t.Fatalf("first-visibility custody not enforced: %+v", firstVis)
		}

		// Simulate restart with fresh SessionQuota: Recover settles quota exactly once.
		freshQuota := NewSessionQuota(1024)
		recoveredPub := &Publisher{Quota: freshQuota}
		rep, err := recoveredPub.Recover(ctx, hostMetaRoot, scratchRoot, "sess-vis")
		testutil.FailErr(t, "Recover after_rename on fresh quota", err)
		if !slices.Equal(rep.CompletedPublications, []string{"visible.txt"}) {
			t.Fatalf("expected completed publication, got %+v", rep)
		}
		if freshQuota.Used("sess-vis") != int64(len("external-bytes")) {
			t.Fatalf("quota after restart recovery = %d, want %d", freshQuota.Used("sess-vis"), len("external-bytes"))
		}
		// Second Recover is a clean no-op and never double-charges quota.
		_, err = recoveredPub.Recover(ctx, hostMetaRoot, scratchRoot, "sess-vis")
		testutil.FailErr(t, "Second Recover", err)
		if freshQuota.Used("sess-vis") != int64(len("external-bytes")) {
			t.Fatalf("quota double-charged on second Recover: %d", freshQuota.Used("sess-vis"))
		}
	})

	t.Run("original-file substitution at staged path is never deleted and preserves recovery evidence", func(t *testing.T) {
		scratchRoot := t.TempDir()
		hostMetaRoot := t.TempDir()
		pub := &Publisher{
			faultHook: func(stage string) error {
				if stage == "after_stage" {
					return errors.New("simulated crash after stage")
				}
				return nil
			},
		}
		_, _ = pub.Publish(ctx, PublishRequest{
			SessionID:    "sess-sub",
			InvocationID: "inv-sub-1",
			ScratchRoot:  scratchRoot,
			HostMetaRoot: hostMetaRoot,
			Destination:  "out.txt",
			Frame: func(limit int64) (FramedPayload, error) {
				return FrameText([]byte("original-stage"), limit, false, nil)
			},
		})

		// Replace the staged temp file with a different inode/file before recovery.
		stageDir := filepath.Join(scratchRoot, filepath.FromSlash(stageSubdir))
		entries, err := os.ReadDir(stageDir)
		testutil.FailErr(t, "readdir stage", err)
		if len(entries) != 1 {
			t.Fatalf("expected 1 staged file, got %d", len(entries))
		}
		stagedAbs := filepath.Join(stageDir, entries[0].Name())
		testutil.FailErr(t, "remove original staged", os.Remove(stagedAbs))
		testutil.FailErr(t, "substitute unrelated file", os.WriteFile(stagedAbs, []byte("unrelated-replacement"), 0o600))

		pub.faultHook = nil
		rep, err := pub.Recover(ctx, hostMetaRoot, scratchRoot, "sess-sub")
		testutil.FailErr(t, "Recover substituted staged file", err)
		if len(rep.RejectedOrphans) != 1 || len(rep.RemovedAbandonedTemps) != 0 {
			t.Fatalf("expected substitution rejected without deleting unrelated file: %+v", rep)
		}
		// Substituted file MUST still exist and intent MUST be preserved as recovery evidence.
		got, err := os.ReadFile(stagedAbs)
		testutil.FailErr(t, "read substituted file", err)
		if string(got) != "unrelated-replacement" {
			t.Fatalf("substituted file altered: %q", string(got))
		}
		intentEntries, err := os.ReadDir(filepath.Join(hostMetaRoot, intentsSubdir))
		testutil.FailErr(t, "readdir intents", err)
		if len(intentEntries) != 1 {
			t.Fatalf("recovery evidence intent was discarded on cleanup refusal: got %d intents", len(intentEntries))
		}
	})

	t.Run("concurrent Recover calls serialize cleanly and settle quota once", func(t *testing.T) {
		scratchRoot := t.TempDir()
		hostMetaRoot := t.TempDir()
		quota := NewSessionQuota(2048)
		pub := &Publisher{
			Quota: quota,
			faultHook: func(stage string) error {
				if stage == "after_ready_intent" {
					return errors.New("simulated crash after ready")
				}
				return nil
			},
		}
		_, _ = pub.Publish(ctx, PublishRequest{
			SessionID:    "sess-conc",
			InvocationID: "inv-conc-1",
			ScratchRoot:  scratchRoot,
			HostMetaRoot: hostMetaRoot,
			Destination:  "conc.txt",
			Frame: func(limit int64) (FramedPayload, error) {
				return FrameText([]byte("concurrent-recover"), limit, false, nil)
			},
		})

		freshQuota := NewSessionQuota(2048)
		recPub := &Publisher{Quota: freshQuota}
		var (
			wg        sync.WaitGroup
			start     = make(chan struct{})
			completed atomic.Int32
		)
		for range 6 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				rep, err := recPub.Recover(ctx, hostMetaRoot, scratchRoot, "sess-conc")
				if err != nil {
					t.Errorf("concurrent Recover err: %v", err)
					return
				}
				completed.Add(int32(len(rep.CompletedPublications)))
			}()
		}
		close(start)
		wg.Wait()

		if completed.Load() != 1 {
			t.Fatalf("expected exactly 1 completed publication across concurrent Recover calls, got %d", completed.Load())
		}
		if freshQuota.Used("sess-conc") != int64(len("concurrent-recover")) {
			t.Fatalf("quota settled %d, want %d", freshQuota.Used("sess-conc"), len("concurrent-recover"))
		}
	})

	t.Run("orphaned mismatched destination is never served as verified content", func(t *testing.T) {
		scratchRoot := t.TempDir()
		hostMetaRoot := t.TempDir()
		pub := &Publisher{
			faultHook: func(stage string) error {
				if stage == "after_rename" {
					return errors.New("simulated crash after rename")
				}
				return nil
			},
		}
		_, _ = pub.Publish(ctx, PublishRequest{
			SessionID:    "sess-orph",
			InvocationID: "inv-orph-1",
			ScratchRoot:  scratchRoot,
			HostMetaRoot: hostMetaRoot,
			Destination:  "orphan.txt",
			Frame: func(limit int64) (FramedPayload, error) {
				return FrameText([]byte("original"), limit, false, nil)
			},
		})
		// Replace destination with foreign bytes before recovery runs.
		testutil.FailErr(t, "replace with orphan", os.WriteFile(filepath.Join(scratchRoot, "orphan.txt"), []byte("foreign!"), 0o600))

		pub.faultHook = nil
		rep, err := pub.Recover(ctx, hostMetaRoot, scratchRoot, "sess-orph")
		testutil.FailErr(t, "Recover orphan", err)
		if !slices.Equal(rep.RejectedOrphans, []string{"orphan.txt"}) || len(rep.CompletedPublications) != 0 {
			t.Fatalf("expected orphan rejection, got %+v", rep)
		}
		assess, err := pub.Provenance.Inspect(hostMetaRoot, scratchRoot, "sess-orph", "orphan.txt", true)
		testutil.FailErr(t, "Inspect orphan", err)
		if assess.Found {
			t.Fatalf("orphaned file must never have verified provenance: %+v", assess)
		}
	})
}

func TestScratchCleanupRemovesWorkingCopy(t *testing.T) {
	stateRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	folders := scratch.New(stateRoot)
	dirs, err := folders.Ensure("sess-clean")
	testutil.FailErr(t, "Ensure session folders", err)

	pub := &Publisher{}
	_, err = pub.Publish(context.Background(), PublishRequest{
		SessionID:    "sess-clean",
		InvocationID: "inv-clean",
		ScratchRoot:  dirs.Scratch,
		HostMetaRoot: hostMetaRoot,
		Destination:  "temp.txt",
		Origin:       OriginInput{Custody: CustodyExternal, ExactMappingValid: true},
		Frame: func(limit int64) (FramedPayload, error) {
			return FrameText([]byte("ephemeral"), limit, false, nil)
		},
	})
	testutil.FailErr(t, "Publish temp.txt", err)

	testutil.FailErr(t, "RemoveScratch", folders.RemoveScratch("sess-clean"))
	if _, statErr := os.Lstat(dirs.Scratch); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("session scratch folder should be completely removed: %v", statErr)
	}
}

type failingSettleQuota struct {
	*SessionQuota
	settleErr error
}

func (f *failingSettleQuota) Settle(ctx context.Context, sessionID, occurrenceID string, finalBytes int64) error {
	if f.settleErr != nil {
		return f.settleErr
	}
	return f.SessionQuota.Settle(ctx, sessionID, occurrenceID, finalBytes)
}

func TestPublisherConcurrentSameOccurrencePublishReplayAndRecover(t *testing.T) {
	ctx := context.Background()
	scratchRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	quota := NewSessionQuota(4096)
	outcomes := newMemoryOutcomeStore()
	pub := &Publisher{Quota: quota, Outcomes: outcomes}

	var producerCalls atomic.Int32
	inFrame := make(chan struct{})
	releaseFrame := make(chan struct{})

	req := PublishRequest{
		SessionID:    "sess-same-occ",
		InvocationID: "inv-same-occ-1",
		ScratchRoot:  scratchRoot,
		HostMetaRoot: hostMetaRoot,
		Destination:  "single.txt",
		Origin:       OriginInput{Custody: CustodyLocal, ExactMappingValid: true},
		Frame: func(limit int64) (FramedPayload, error) {
			if producerCalls.Add(1) == 1 {
				close(inFrame)
				<-releaseFrame
			}
			return FrameText([]byte("single-producer-payload"), limit, false, nil)
		},
	}

	const concurrentPublishes = 5
	receipts := make([]Receipt, concurrentPublishes)
	errs := make([]error, concurrentPublishes)
	var wg sync.WaitGroup

	// Start first publisher and wait until it is inside Frame.
	wg.Add(1)
	go func() {
		defer wg.Done()
		receipts[0], errs[0] = pub.Publish(ctx, req)
	}()
	<-inFrame

	// Launch overlapping same-occurrence Publish/replay calls AND a concurrent Recover
	// while publisher 0 is live.
	for i := 1; i < concurrentPublishes; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			receipts[idx], errs[idx] = pub.Publish(ctx, req)
		}(i)
	}
	var recoverErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, recoverErr = pub.Recover(ctx, hostMetaRoot, scratchRoot, "sess-same-occ")
	}()

	close(releaseFrame)
	wg.Wait()

	testutil.FailErr(t, "concurrent Recover", recoverErr)
	if producerCalls.Load() != 1 {
		t.Fatalf("overlapping same-occurrence calls invoked producer %d times, want 1", producerCalls.Load())
	}
	wantBytes := int64(len("single-producer-payload"))
	if quota.Used("sess-same-occ") != wantBytes || quota.Reserved("sess-same-occ") != 0 {
		t.Fatalf("quota used=%d reserved=%d, want %d and 0", quota.Used("sess-same-occ"), quota.Reserved("sess-same-occ"), wantBytes)
	}
	for i := range concurrentPublishes {
		testutil.FailErr(t, "publish/replay result", errs[i])
		if receipts[i].SHA256 == "" || receipts[i].SHA256 != receipts[0].SHA256 || receipts[i].Bytes != wantBytes {
			t.Fatalf("caller %d receipt mismatch: %+v vs %+v", i, receipts[i], receipts[0])
		}
	}
}

func TestPublisherPostRenameSettlementFailureAcrossRestartConsistent(t *testing.T) {
	ctx := context.Background()
	scratchRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	baseQuota := NewSessionQuota(4096)
	failQuota := &failingSettleQuota{SessionQuota: baseQuota, settleErr: errors.New("quota store io error")}
	outcomes := newMemoryOutcomeStore()
	pub := &Publisher{Quota: failQuota, Outcomes: outcomes}

	_, err := pub.Publish(ctx, PublishRequest{
		SessionID:    "sess-postfail",
		InvocationID: "inv-postfail-1",
		ScratchRoot:  scratchRoot,
		HostMetaRoot: hostMetaRoot,
		Destination:  "postfail.txt",
		Origin: OriginInput{
			Custody:           CustodyExternal,
			SourceURLs:        []string{"https://example.test/postfail"},
			ExactMappingValid: true,
		},
		Frame: func(limit int64) (FramedPayload, error) {
			return FrameText([]byte("external-postfail"), limit, false, nil)
		},
	})
	if err == nil {
		t.Fatalf("expected post-rename settlement failure")
	}

	// Verify the recorded outcome is a failure.
	recorded, found, lookupErr := outcomes.LookupExportOutcome(ctx, "sess-postfail", "inv-postfail-1")
	testutil.FailErr(t, "lookup post-rename failure outcome", lookupErr)
	if !found || recorded.Succeeded {
		t.Fatalf("expected failed outcome recorded, got found=%v outcome=%+v", found, recorded)
	}

	// Simulate restart with healthy quota: Recover must NOT contradict the
	// delivered failure outcome, MUST charge retained bytes exactly once, MUST
	// persist conservative custody durably AFTER the failed intent is removed,
	// and must never double-charge on repeated Recover calls.
	restartedQuota := NewSessionQuota(4096)
	restartedPub := &Publisher{Quota: restartedQuota, Outcomes: outcomes}
	rep, err := restartedPub.Recover(ctx, hostMetaRoot, scratchRoot, "sess-postfail")
	testutil.FailErr(t, "Recover after post-rename failure", err)
	if len(rep.CompletedPublications) != 0 {
		t.Fatalf("recovery contradicted delivered post-rename failure: %+v", rep)
	}
	wantBytes := int64(len("external-postfail"))
	if restartedQuota.Used("sess-postfail") != wantBytes {
		t.Fatalf("retained post-rename bytes escaped quota accounting: used=%d want %d", restartedQuota.Used("sess-postfail"), wantBytes)
	}
	// Confirm failed intent is cleared and second Recover does not double-charge.
	intentEntries, err := os.ReadDir(filepath.Join(hostMetaRoot, intentsSubdir))
	testutil.FailErr(t, "readdir intents after post-rename recovery", err)
	if len(intentEntries) != 0 {
		t.Fatalf("expected failed intent cleared after settlement, found %d", len(intentEntries))
	}
	_, err = restartedPub.Recover(ctx, hostMetaRoot, scratchRoot, "sess-postfail")
	testutil.FailErr(t, "Second Recover after post-rename failure", err)
	if restartedQuota.Used("sess-postfail") != wantBytes {
		t.Fatalf("quota double-charged on second Recover: used=%d want %d", restartedQuota.Used("sess-postfail"), wantBytes)
	}
	afterRec, found, lookupErr := outcomes.LookupExportOutcome(ctx, "sess-postfail", "inv-postfail-1")
	testutil.FailErr(t, "lookup outcome after restart recovery", lookupErr)
	if !found || afterRec.Succeeded {
		t.Fatalf("outcome contradicted after restart recovery: %+v", afterRec)
	}

	// AFTER recovery (with failed intent removed!), conservative external custody
	// must still be durably enforced with exact mapping invalidated.
	assess, err := restartedPub.Provenance.Inspect(hostMetaRoot, scratchRoot, "sess-postfail", "postfail.txt", true)
	testutil.FailErr(t, "Inspect post-rename file custody after recovery", err)
	if !assess.Found || assess.PendingIntent || assess.ExactMappingValid || !assess.ExternalUntrusted || !slices.Equal(assess.SourceURLs, []string{"https://example.test/postfail"}) {
		t.Fatalf("durable conservative custody lost after recovery: %+v", assess)
	}

	// Subsequent unrelated replacement at the same path stays untouched by recovery.
	testutil.FailErr(t, "replace with unrelated file", os.WriteFile(filepath.Join(scratchRoot, "postfail.txt"), []byte("user-replacement"), 0o600))
	_, err = restartedPub.Recover(ctx, hostMetaRoot, scratchRoot, "sess-postfail")
	testutil.FailErr(t, "Recover with unrelated replacement", err)
	got, err := os.ReadFile(filepath.Join(scratchRoot, "postfail.txt"))
	testutil.FailErr(t, "read unrelated replacement", err)
	if string(got) != "user-replacement" {
		t.Fatalf("unrelated replacement altered: %q", string(got))
	}
}

func TestRemoveStagedFileFailsClosedWithoutFingerprint(t *testing.T) {
	scratchRoot := t.TempDir()
	stagedRel := stageSubdir + "/no-fp.tmp"
	stagedAbs := filepath.Join(scratchRoot, filepath.FromSlash(stagedRel))
	testutil.FailErr(t, "mkdir stage", os.MkdirAll(filepath.Dir(stagedAbs), 0o700))
	payload := []byte("exact-staged-bytes")
	testutil.FailErr(t, "write staged", os.WriteFile(stagedAbs, payload, 0o600))
	id, err := fspath.EntryIdentity(stagedAbs)
	testutil.FailErr(t, "EntryIdentity", err)

	// No fingerprint and no digest -> must fail closed and preserve file.
	if err := removeStagedFile(scratchRoot, stagedRel, id, "", nil); !errors.Is(err, ErrProvenanceMismatch) {
		t.Fatalf("missing fingerprint and digest err = %v, want ErrProvenanceMismatch", err)
	}
	if _, statErr := os.Lstat(stagedAbs); statErr != nil {
		t.Fatalf("file was deleted despite missing fingerprint and digest: %v", statErr)
	}

	// No fingerprint and mismatched digest -> must fail closed and preserve file.
	if err := removeStagedFile(scratchRoot, stagedRel, id, "0000000000000000000000000000000000000000000000000000000000000000", nil); !errors.Is(err, ErrProvenanceMismatch) {
		t.Fatalf("mismatched digest without fingerprint err = %v, want ErrProvenanceMismatch", err)
	}
	if _, statErr := os.Lstat(stagedAbs); statErr != nil {
		t.Fatalf("file was deleted despite digest mismatch: %v", statErr)
	}

	// No fingerprint even with matching digest -> MUST still fail closed and
	// preserve file (never delete merely because contents match).
	sum := sha256.Sum256(payload)
	if err := removeStagedFile(scratchRoot, stagedRel, id, hex.EncodeToString(sum[:]), nil); !errors.Is(err, ErrProvenanceMismatch) {
		t.Fatalf("missing fingerprint with matching digest err = %v, want ErrProvenanceMismatch", err)
	}
	if _, statErr := os.Lstat(stagedAbs); statErr != nil {
		t.Fatalf("file was deleted on digest alone without stat fingerprint: %v", statErr)
	}

	// Bound identity + matching stat fingerprint + matching digest -> succeeds safely.
	info, err := os.Lstat(stagedAbs)
	testutil.FailErr(t, "lstat staged", err)
	fp, ok := scratch.StatFingerprintFromInfo(info)
	if !ok {
		t.Skip("stat fingerprint unavailable on this platform")
	}
	testutil.FailErr(t, "removeStagedFile with bound identity and fingerprint", removeStagedFile(scratchRoot, stagedRel, id, hex.EncodeToString(sum[:]), &fp))
	if _, statErr := os.Lstat(stagedAbs); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("expected file removed after full bound match, stat err = %v", statErr)
	}
}

//nolint:funlen // Staging-to-identity interruption matrix covering same-byte replacements.
func TestPublisherCrashBetweenStagingReplaceAndIdentityBinding(t *testing.T) {
	ctx := context.Background()

	t.Run("same-byte replacement with different inode BEFORE identity binding holds quota before/after restart until removed", func(t *testing.T) {
		scratchRoot := t.TempDir()
		hostMetaRoot := t.TempDir()
		const payload = "staged-before-id"
		payloadLen := int64(len(payload))
		unrelated := filepath.Join(scratchRoot, "unrelated.txt")
		testutil.FailErr(t, "write unrelated", os.WriteFile(unrelated, []byte("keep"), 0o600))

		// Tight quota: exactly enough for payloadLen so a second invocation cannot
		// consume those bytes while the ambiguous staged file remains on disk.
		quota := NewSessionQuota(payloadLen)
		pub := &Publisher{
			Quota: quota,
			faultHook: func(stage string) error {
				if stage == "after_stage_replace" {
					return errors.New("simulated crash between Replace and identity binding")
				}
				return nil
			},
		}
		_, err := pub.Publish(ctx, PublishRequest{
			SessionID:    "sess-preid",
			InvocationID: "inv-preid-1",
			ScratchRoot:  scratchRoot,
			HostMetaRoot: hostMetaRoot,
			Destination:  "out.txt",
			Frame: func(limit int64) (FramedPayload, error) {
				return FrameText([]byte(payload), limit, false, nil)
			},
		})
		if err == nil {
			t.Fatalf("expected simulated crash error")
		}
		// 1. Before restart: hold stays active so another invocation cannot consume those bytes.
		if quota.Reserved("sess-preid") != payloadLen {
			t.Fatalf("expected conservative hold %d before restart, got %d", payloadLen, quota.Reserved("sess-preid"))
		}
		pub.faultHook = nil
		if _, err := pub.Publish(ctx, PublishRequest{
			SessionID:    "sess-preid",
			InvocationID: "inv-preid-competitor-before",
			ScratchRoot:  scratchRoot,
			HostMetaRoot: hostMetaRoot,
			Destination:  "other.txt",
			Frame: func(limit int64) (FramedPayload, error) {
				return FrameText([]byte("x"), limit, false, nil)
			},
		}); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("competitor before restart err = %v, want ErrQuotaExceeded", err)
		}

		// Replace with identical bytes on a distinct inode (write temp + rename).
		stageDir := filepath.Join(scratchRoot, filepath.FromSlash(stageSubdir))
		entries, err := os.ReadDir(stageDir)
		testutil.FailErr(t, "readdir stage", err)
		if len(entries) != 1 {
			t.Fatalf("expected 1 staged file, got %d", len(entries))
		}
		stagedAbs := filepath.Join(stageDir, entries[0].Name())
		otherAbs := filepath.Join(stageDir, "distinct-inode.other")
		testutil.FailErr(t, "write same-byte distinct inode", os.WriteFile(otherAbs, []byte(payload), 0o600))
		testutil.FailErr(t, "rename over staged", os.Rename(otherAbs, stagedAbs))

		// 2. After restart (fresh SessionQuota): Recover restores conservative hold
		// without deleting the ambiguous file, blocking another invocation.
		freshQuota := NewSessionQuota(payloadLen)
		restartedPub := &Publisher{Quota: freshQuota}
		rep, err := restartedPub.Recover(ctx, hostMetaRoot, scratchRoot, "sess-preid")
		testutil.FailErr(t, "Recover after_stage_replace", err)
		if len(rep.RejectedOrphans) != 1 || len(rep.RemovedAbandonedTemps) != 0 {
			t.Fatalf("expected ambiguous pre-id file preserved without deletion, got %+v", rep)
		}
		if freshQuota.Reserved("sess-preid") != payloadLen || freshQuota.Used("sess-preid") != 0 {
			t.Fatalf("after restart recovery: reserved=%d used=%d, want %d and 0", freshQuota.Reserved("sess-preid"), freshQuota.Used("sess-preid"), payloadLen)
		}
		if _, err := restartedPub.Publish(ctx, PublishRequest{
			SessionID:    "sess-preid",
			InvocationID: "inv-preid-competitor-after",
			ScratchRoot:  scratchRoot,
			HostMetaRoot: hostMetaRoot,
			Destination:  "other.txt",
			Frame: func(limit int64) (FramedPayload, error) {
				return FrameText([]byte("x"), limit, false, nil)
			},
		}); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("competitor after restart err = %v, want ErrQuotaExceeded", err)
		}

		// 3. Repeated recovery must never double-charge.
		_, err = restartedPub.Recover(ctx, hostMetaRoot, scratchRoot, "sess-preid")
		testutil.FailErr(t, "Second Recover after_stage_replace", err)
		if freshQuota.Reserved("sess-preid") != payloadLen || freshQuota.Used("sess-preid") != 0 {
			t.Fatalf("repeated recovery double-charged: reserved=%d used=%d", freshQuota.Reserved("sess-preid"), freshQuota.Used("sess-preid"))
		}

		got, err := os.ReadFile(stagedAbs)
		testutil.FailErr(t, "read preserved same-byte replacement", err)
		if string(got) != payload {
			t.Fatalf("preserved replacement altered: %q", string(got))
		}
		intentEntries, err := os.ReadDir(filepath.Join(hostMetaRoot, intentsSubdir))
		testutil.FailErr(t, "readdir intents", err)
		if len(intentEntries) != 1 {
			t.Fatalf("expected ambiguous recovery evidence preserved, got %d intents", len(intentEntries))
		}

		// 4. Removing the ambiguous entry and recovering clears the hold while
		// preserving unrelated files.
		testutil.FailErr(t, "remove ambiguous entry", os.Remove(stagedAbs))
		_, err = restartedPub.Recover(ctx, hostMetaRoot, scratchRoot, "sess-preid")
		testutil.FailErr(t, "Recover after ambiguous entry removed", err)
		if freshQuota.Reserved("sess-preid") != 0 || freshQuota.Used("sess-preid") != 0 {
			t.Fatalf("hold not cleared after ambiguous entry removed: reserved=%d used=%d", freshQuota.Reserved("sess-preid"), freshQuota.Used("sess-preid"))
		}
		if avail, _ := freshQuota.Available(ctx, "sess-preid"); avail != payloadLen {
			t.Fatalf("available quota after clearing hold = %d, want %d", avail, payloadLen)
		}
		keepBytes, err := os.ReadFile(unrelated)
		testutil.FailErr(t, "read unrelated file", err)
		if string(keepBytes) != "keep" {
			t.Fatalf("unrelated file altered: %q", string(keepBytes))
		}
	})

	t.Run("same-byte replacement with different inode AFTER identity binding is refused and preserved", func(t *testing.T) {
		scratchRoot := t.TempDir()
		hostMetaRoot := t.TempDir()
		pub := &Publisher{
			faultHook: func(stage string) error {
				if stage == "after_stage" {
					return errors.New("simulated crash after identity binding")
				}
				return nil
			},
		}
		const payload = "same-bytes-different-inode"
		_, _ = pub.Publish(ctx, PublishRequest{
			SessionID:    "sess-postid-sub",
			InvocationID: "inv-postid-sub-1",
			ScratchRoot:  scratchRoot,
			HostMetaRoot: hostMetaRoot,
			Destination:  "out.txt",
			Frame: func(limit int64) (FramedPayload, error) {
				return FrameText([]byte(payload), limit, false, nil)
			},
		})
		stageDir := filepath.Join(scratchRoot, filepath.FromSlash(stageSubdir))
		entries, err := os.ReadDir(stageDir)
		testutil.FailErr(t, "readdir stage", err)
		if len(entries) != 1 {
			t.Fatalf("expected 1 staged file, got %d", len(entries))
		}
		stagedAbs := filepath.Join(stageDir, entries[0].Name())
		otherAbs := filepath.Join(stageDir, "distinct-inode.other")
		testutil.FailErr(t, "write same-byte distinct inode", os.WriteFile(otherAbs, []byte(payload), 0o600))
		testutil.FailErr(t, "rename over staged", os.Rename(otherAbs, stagedAbs))

		pub.faultHook = nil
		rep, err := pub.Recover(ctx, hostMetaRoot, scratchRoot, "sess-postid-sub")
		testutil.FailErr(t, "Recover same-byte different-inode post-id temp", err)
		if len(rep.RejectedOrphans) != 1 || len(rep.RemovedAbandonedTemps) != 0 {
			t.Fatalf("expected same-byte different-inode replacement rejected without removal, got %+v", rep)
		}
		got, err := os.ReadFile(stagedAbs)
		testutil.FailErr(t, "read preserved replacement", err)
		if string(got) != payload {
			t.Fatalf("preserved replacement altered: %q", string(got))
		}
		intentEntries, err := os.ReadDir(filepath.Join(hostMetaRoot, intentsSubdir))
		testutil.FailErr(t, "readdir intents", err)
		if len(intentEntries) != 1 {
			t.Fatalf("expected recovery evidence preserved, got %d intents", len(intentEntries))
		}
	})
}

//nolint:funlen // Quota reconciliation matrix across staging, ready, and post-rename failures.
func TestCentralizedQuotaReconciliationAcrossFailurePaths(t *testing.T) {
	ctx := context.Background()

	t.Run("ordinary cleanup failure holds quota immediately and after restart", func(t *testing.T) {
		scratchRoot := t.TempDir()
		hostMetaRoot := t.TempDir()
		const payload = "ordinary-cleanup-fail"
		payloadLen := int64(len(payload))
		quota := NewSessionQuota(payloadLen)
		pub := &Publisher{Quota: quota}

		// Force ordinary failWithIntent where staged file exists with mismatched
		// identity (cleanup fails) by simulating rename collision after swapping staged file.
		// Even simpler: pre-create destination collision and swap staged file in after_ready_intent
		// without returning a crash error!
		testutil.FailErr(t, "create colliding dest", os.WriteFile(filepath.Join(scratchRoot, "collide.txt"), []byte("existing"), 0o600))
		// First stage to a free dest, then create collide.txt AND replace staged file inside after_ready_intent.
		testutil.FailErr(t, "remove collide", os.Remove(filepath.Join(scratchRoot, "collide.txt")))
		pub.faultHook = func(stage string) error {
			if stage == "after_ready_intent" {
				// Create destination occupant so rename fails with ErrDestinationExists,
				// and substitute staged file with a distinct inode so guarded cleanup fails!
				if err := os.WriteFile(filepath.Join(scratchRoot, "collide.txt"), []byte("occupant"), 0o600); err != nil {
					return err
				}
				stageDir := filepath.Join(scratchRoot, filepath.FromSlash(stageSubdir))
				entries, err := os.ReadDir(stageDir)
				if err != nil || len(entries) != 1 {
					return errors.New("expected 1 staged file")
				}
				stagedAbs := filepath.Join(stageDir, entries[0].Name())
				otherAbs := filepath.Join(stageDir, "sub.other")
				if err := os.WriteFile(otherAbs, []byte(payload), 0o600); err != nil {
					return err
				}
				return os.Rename(otherAbs, stagedAbs)
			}
			return nil
		}

		_, err := pub.Publish(ctx, PublishRequest{
			SessionID:    "sess-cleanfail",
			InvocationID: "inv-cleanfail-1",
			ScratchRoot:  scratchRoot,
			HostMetaRoot: hostMetaRoot,
			Destination:  "collide.txt",
			Frame: func(limit int64) (FramedPayload, error) {
				return FrameText([]byte(payload), limit, false, nil)
			},
		})
		if !errors.Is(err, ErrCleanupFailed) {
			t.Fatalf("expected ErrCleanupFailed on ordinary cleanup failure, got %v", err)
		}
		// Immediately (before restart), another invocation cannot consume those bytes!
		if quota.Reserved("sess-cleanfail") != payloadLen {
			t.Fatalf("expected immediate quota hold %d, got %d", payloadLen, quota.Reserved("sess-cleanfail"))
		}
		pub.faultHook = nil
		if _, err := pub.Publish(ctx, PublishRequest{
			SessionID:    "sess-cleanfail",
			InvocationID: "inv-cleanfail-competitor",
			ScratchRoot:  scratchRoot,
			HostMetaRoot: hostMetaRoot,
			Destination:  "other.txt",
			Frame: func(limit int64) (FramedPayload, error) {
				return FrameText([]byte("x"), limit, false, nil)
			},
		}); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("competitor immediately after cleanup failure err = %v, want ErrQuotaExceeded", err)
		}

		// After restart, Recover restores the hold and preserves the substituted file.
		freshQuota := NewSessionQuota(payloadLen)
		restarted := &Publisher{Quota: freshQuota}
		_, err = restarted.Recover(ctx, hostMetaRoot, scratchRoot, "sess-cleanfail")
		testutil.FailErr(t, "Recover after ordinary cleanup failure", err)
		if freshQuota.Reserved("sess-cleanfail") != payloadLen {
			t.Fatalf("expected restored hold %d after restart, got %d", payloadLen, freshQuota.Reserved("sess-cleanfail"))
		}
	})

	t.Run("failed post-rename settlement holds quota immediately before restart", func(t *testing.T) {
		scratchRoot := t.TempDir()
		hostMetaRoot := t.TempDir()
		const payload = "post-rename-hold"
		payloadLen := int64(len(payload))
		baseQuota := NewSessionQuota(payloadLen)
		failQuota := &failingSettleQuota{SessionQuota: baseQuota, settleErr: errors.New("settle io failure")}
		pub := &Publisher{Quota: failQuota}

		_, err := pub.Publish(ctx, PublishRequest{
			SessionID:    "sess-prhold",
			InvocationID: "inv-prhold-1",
			ScratchRoot:  scratchRoot,
			HostMetaRoot: hostMetaRoot,
			Destination:  "retained.txt",
			Frame: func(limit int64) (FramedPayload, error) {
				return FrameText([]byte(payload), limit, false, nil)
			},
		})
		if err == nil {
			t.Fatalf("expected settle error")
		}
		// Immediately (before restart!), retained post-rename bytes must stay held.
		if baseQuota.Reserved("sess-prhold") != payloadLen {
			t.Fatalf("post-rename retained bytes escaped immediate hold: reserved=%d want %d", baseQuota.Reserved("sess-prhold"), payloadLen)
		}
		if _, err := pub.Publish(ctx, PublishRequest{
			SessionID:    "sess-prhold",
			InvocationID: "inv-prhold-competitor",
			ScratchRoot:  scratchRoot,
			HostMetaRoot: hostMetaRoot,
			Destination:  "other.txt",
			Frame: func(limit int64) (FramedPayload, error) {
				return FrameText([]byte("x"), limit, false, nil)
			},
		}); !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("competitor immediately after post-rename failure err = %v, want ErrQuotaExceeded", err)
		}
	})

	t.Run("disappearance after ready releases quota hold", func(t *testing.T) {
		scratchRoot := t.TempDir()
		hostMetaRoot := t.TempDir()
		const payload = "disappeared-after-ready"
		payloadLen := int64(len(payload))
		quota := NewSessionQuota(payloadLen)
		pub := &Publisher{
			Quota: quota,
			faultHook: func(stage string) error {
				if stage == "after_ready_intent" {
					return errors.New("crash after ready")
				}
				return nil
			},
		}
		_, _ = pub.Publish(ctx, PublishRequest{
			SessionID:    "sess-disappear",
			InvocationID: "inv-disappear-1",
			ScratchRoot:  scratchRoot,
			HostMetaRoot: hostMetaRoot,
			Destination:  "gone.txt",
			Frame: func(limit int64) (FramedPayload, error) {
				return FrameText([]byte(payload), limit, false, nil)
			},
		})
		if quota.Reserved("sess-disappear") != payloadLen {
			t.Fatalf("expected hold %d after ready crash, got %d", payloadLen, quota.Reserved("sess-disappear"))
		}

		// Remove the staged file so neither staged nor destination exists.
		stageDir := filepath.Join(scratchRoot, filepath.FromSlash(stageSubdir))
		entries, err := os.ReadDir(stageDir)
		testutil.FailErr(t, "readdir stage", err)
		for _, e := range entries {
			testutil.FailErr(t, "remove staged", os.Remove(filepath.Join(stageDir, e.Name())))
		}

		pub.faultHook = nil
		_, err = pub.Recover(ctx, hostMetaRoot, scratchRoot, "sess-disappear")
		testutil.FailErr(t, "Recover after disappearance", err)
		if quota.Reserved("sess-disappear") != 0 || quota.Used("sess-disappear") != 0 {
			t.Fatalf("expected hold cleared when nothing remains: reserved=%d used=%d", quota.Reserved("sess-disappear"), quota.Used("sess-disappear"))
		}
		if avail, _ := quota.Available(ctx, "sess-disappear"); avail != payloadLen {
			t.Fatalf("available = %d, want %d", avail, payloadLen)
		}
	})

	t.Run("cancelled context propagates Hold error in Recover", func(t *testing.T) {
		scratchRoot := t.TempDir()
		quota := NewSessionQuota(1024)
		pub := &Publisher{Quota: quota}
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		intent := PublicationIntent{
			SessionID:    "sess-cancel",
			InvocationID: "inv-cancel-1",
			StagedRel:    stageSubdir + "/x.tmp",
			Bytes:        10,
		}
		testutil.FailErr(t, "mkdir stage", os.MkdirAll(filepath.Join(scratchRoot, filepath.FromSlash(stageSubdir)), 0o700))
		testutil.FailErr(t, "write staged", os.WriteFile(filepath.Join(scratchRoot, filepath.FromSlash(intent.StagedRel)), []byte("0123456789"), 0o600))
		if _, err := pub.reconcileIntentQuota(cancelled, scratchRoot, intent); !errors.Is(err, context.Canceled) {
			t.Fatalf("reconcileIntentQuota with cancelled ctx err = %v, want context.Canceled", err)
		}
	})
}

func TestPublisherFormatErrorAfterRenameTruncatedRecoveryAndFailBeforeStagingPersistence(t *testing.T) {
	ctx := context.Background()

	t.Run("FormatResponse error fails before rename", func(t *testing.T) {
		scratchRoot := t.TempDir()
		hostMetaRoot := t.TempDir()
		rec := newMemoryOutcomeStore()
		pub := &Publisher{Quota: NewSessionQuota(1 << 20), Outcomes: rec}
		_, err := pub.Publish(ctx, PublishRequest{
			SessionID:              "sess-fmt",
			InvocationID:           "inv-fmt-1",
			ScratchRoot:            scratchRoot,
			HostMetaRoot:           hostMetaRoot,
			Destination:            "fmt-fail.json",
			ConfiguredSpillCeiling: 1024,
			Origin:                 OriginInput{Custody: CustodyLocal, SourceTool: "command_output"},
			Frame: func(int64) (FramedPayload, error) {
				return FramedPayload{Format: FormatJSON, Bytes: []byte(`{"ok":1}`), Complete: true}, nil
			},
			FormatResponse: func(Receipt) (string, error) {
				return "", errors.New("format response boom")
			},
		})
		if err == nil || !strings.Contains(err.Error(), "format response boom") {
			t.Fatalf("expected FormatResponse error, got %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(scratchRoot, "fmt-fail.json")); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("destination must not be renamed when FormatResponse fails: %v", statErr)
		}
	})

	t.Run("interruption after_rename recovers truncated ResponseBody with continuation intact", func(t *testing.T) {
		scratchRoot := t.TempDir()
		hostMetaRoot := t.TempDir()
		rec := newMemoryOutcomeStore()
		quota := NewSessionQuota(1 << 20)
		wantBody := `{"view":"scan.findings","next_cursor":"cur-9","next_offset":9,"saved":{"path":"@scratch/trunc.jsonl","format":"jsonl","bytes":14,"complete":false,"export_truncated":true}}`
		var frameCalls atomic.Int32

		crashPub := &Publisher{
			Quota:    quota,
			Outcomes: rec,
			faultHook: func(stage string) error {
				if stage == "after_rename" {
					return errors.New("simulated crash after rename before intentPublished")
				}
				return nil
			},
		}
		_, err := crashPub.Publish(ctx, PublishRequest{
			SessionID:              "sess-trunc",
			InvocationID:           "inv-trunc-1",
			ScratchRoot:            scratchRoot,
			HostMetaRoot:           hostMetaRoot,
			Destination:            "trunc.jsonl",
			ConfiguredSpillCeiling: 1024,
			Origin:                 OriginInput{Custody: CustodyLocal, SourceTool: "command_output"},
			Frame: func(int64) (FramedPayload, error) {
				frameCalls.Add(1)
				rows := int64(2)
				return FramedPayload{
					Format:          FormatJSONL,
					Bytes:           []byte("{\"a\":1}\n{\"b\":2}\n"),
					Complete:        false,
					ExportTruncated: true,
					Rows:            &rows,
				}, nil
			},
			FormatResponse: func(Receipt) (string, error) {
				return wantBody, nil
			},
		})
		if err == nil {
			t.Fatal("expected simulated after_rename failure")
		}

		// Recovery via fresh Service (simulating restart) must recover exact
		// truncated ResponseBody with next_cursor intact and 0 re-execution!
		freshSvc := NewService(NewSessionQuota(1<<20), rec)
		rep, recErr := freshSvc.Recover(ctx, hostMetaRoot, scratchRoot, "sess-trunc")
		testutil.FailErr(t, "Recover after_rename", recErr)
		if len(rep.CompletedPublications) != 1 {
			t.Fatalf("CompletedPublications = %v, want 1", rep.CompletedPublications)
		}
		stored, ok, lookupErr := rec.LookupExportOutcome(ctx, "sess-trunc", "inv-trunc-1")
		testutil.FailErr(t, "LookupExportOutcome", lookupErr)
		if !ok || !stored.Succeeded || stored.ResponseBody != wantBody {
			t.Fatalf("recovered truncated response lost continuation: ok=%v stored=%+v", ok, stored)
		}
		if frameCalls.Load() != 1 {
			t.Fatalf("recovery re-executed Frame: %d", frameCalls.Load())
		}
	})

	t.Run("failBeforeStaging persistence failure writes durable intentFailed and reconciles without re-execution", func(t *testing.T) {
		scratchRoot := t.TempDir()
		hostMetaRoot := t.TempDir()
		rec := newMemoryOutcomeStore()
		rec.failErr = errors.New("simulated sqlite failure before staging")
		wantFallback := AttachExportFailure(`{"hits":[{"id":"h1"}]}`, "too-big.json", ErrRecordTooLarge)

		pub := &Publisher{Quota: NewSessionQuota(1 << 20), Outcomes: rec}
		_, err := pub.Publish(ctx, PublishRequest{
			SessionID:              "sess-fbs",
			InvocationID:           "inv-fbs-1",
			ScratchRoot:            scratchRoot,
			HostMetaRoot:           hostMetaRoot,
			Destination:            "too-big.json",
			ConfiguredSpillCeiling: 16,
			Origin:                 OriginInput{Custody: CustodyLocal, SourceTool: "command_output"},
			Frame: func(int64) (FramedPayload, error) {
				return FramedPayload{}, ErrRecordTooLarge
			},
			FallbackResponse: func(exportErr error) string {
				return AttachExportFailure(`{"hits":[{"id":"h1"}]}`, "too-big.json", exportErr)
			},
		})
		if !errors.Is(err, ErrRecordTooLarge) {
			t.Fatalf("expected ErrRecordTooLarge, got %v", err)
		}

		// Restore healthy outcome store; LookupReplay reconciles durable intentFailed
		// into the outcome store and returns the recorded failure + bounded fallback!
		rec.failErr = nil
		freshSvc := NewService(NewSessionQuota(1<<20), rec)
		_, replayed, found, replayErr := freshSvc.LookupReplay(ctx, "sess-fbs", "inv-fbs-1", scratchRoot, hostMetaRoot, "too-big.json", func(context.Context, Destination) error { return nil })
		testutil.FailErr(t, "LookupReplay reconciles failBeforeStaging intentFailed", replayErr)
		if !found || replayed.Succeeded || replayed.ResponseBody != wantFallback {
			t.Fatalf("replayed failBeforeStaging outcome mismatch: found=%v out=%+v", found, replayed)
		}
		stored, ok, lookupErr := rec.LookupExportOutcome(ctx, "sess-fbs", "inv-fbs-1")
		testutil.FailErr(t, "LookupExportOutcome after failBeforeStaging recovery", lookupErr)
		if !ok || stored.Succeeded || stored.ResponseBody != wantFallback {
			t.Fatalf("outcome store missing reconciled failBeforeStaging record: ok=%v stored=%+v", ok, stored)
		}
	})
}
