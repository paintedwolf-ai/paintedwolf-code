package scratchexport

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
)

type recordingOutcomes struct {
	mu      sync.Mutex
	entries []ExportOutcome
}

func (r *recordingOutcomes) RecordExportOutcome(_ context.Context, _, _ string, outcome ExportOutcome) error {
	r.mu.Lock()
	r.entries = append(r.entries, outcome)
	r.mu.Unlock()
	return nil
}

func TestPublisherEndToEndAndPreflightBeforeProducer(t *testing.T) {
	scratchRoot := t.TempDir()
	testutil.FailErr(t, "mkdir reports", os.Mkdir(filepath.Join(scratchRoot, "reports"), 0o700))

	quota := NewSessionQuota(1024)
	outcomes := &recordingOutcomes{}
	pub := &Publisher{Quota: quota, Outcomes: outcomes}

	// Known-invalid destination must fail BEFORE invoking Frame (consuming/effectful producer).
	producerCalled := false
	_, err := pub.Publish(context.Background(), PublishRequest{
		SessionID:    "sess-1",
		InvocationID: "inv-bad",
		ScratchRoot:  scratchRoot,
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
		Destination:            "reports/mixed.jsonl",
		ConfiguredSpillCeiling: 512,
		Origin: OriginInput{
			Custody:           CustodyMixed,
			SourceHandle:      "recall#4",
			SourceTool:        "recall",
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

	// Verify provenance is bound to session, file version, and digest.
	assess, err := pub.Provenance.Inspect(scratchRoot, "sess-1", "reports/mixed.jsonl", true)
	testutil.FailErr(t, "Inspect published file", err)
	if !assess.Found || assess.Mutated || !assess.ExactMappingValid || !assess.ExternalUntrusted || assess.Custody != CustodyMixed {
		t.Fatalf("unexpected custody assessment: %+v", assess)
	}
	if !slices.Equal(assess.SourceURLs, []string{"https://example.test/doc"}) {
		t.Fatalf("source URLs = %v, want [https://example.test/doc]", assess.SourceURLs)
	}

	// Cross-session lookup is refused.
	if _, err := pub.Provenance.Inspect(scratchRoot, "sess-other", "reports/mixed.jsonl", true); !errors.Is(err, ErrSessionMismatch) {
		t.Fatalf("cross-session inspect err = %v, want ErrSessionMismatch", err)
	}

	// Editing the scratch copy invalidates exact mappings while preserving conservative external custody.
	absFile := filepath.Join(scratchRoot, "reports", "mixed.jsonl")
	testutil.FailErr(t, "tamper scratch copy", os.WriteFile(absFile, []byte("{\"edited\":true}\n"), 0o600))
	edited, err := pub.Provenance.Inspect(scratchRoot, "sess-1", "reports/mixed.jsonl", true)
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
			// Even with identical bytes, a second distinct call to the same destination must fail.
			_, err := pub.Publish(context.Background(), PublishRequest{
				SessionID:    "sess-race",
				InvocationID: "inv-" + string(rune('a'+idx)),
				ScratchRoot:  scratchRoot,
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

func TestPublisherCrashRecoveryMatrix(t *testing.T) {
	ctx := context.Background()

	t.Run("crash during staging removes only intent-identified temp", func(t *testing.T) {
		scratchRoot := t.TempDir()
		unrelated := filepath.Join(scratchRoot, "keep-me.txt")
		testutil.FailErr(t, "write unrelated", os.WriteFile(unrelated, []byte("untouched"), 0o600))

		pub := &Publisher{
			faultHook: func(stage string) error {
				if stage == "after_stage" {
					return errors.New("simulated crash after stage")
				}
				return nil
			},
		}
		_, err := pub.Publish(ctx, PublishRequest{
			SessionID:    "sess-rec",
			InvocationID: "inv-stage-crash",
			ScratchRoot:  scratchRoot,
			Destination:  "out.txt",
			Frame: func(limit int64) (FramedPayload, error) {
				return FrameText([]byte("staged"), limit, false, nil)
			},
		})
		if err == nil {
			t.Fatalf("expected simulated crash error")
		}

		pub.faultHook = nil
		rep, err := pub.Recover(ctx, scratchRoot, "sess-rec")
		testutil.FailErr(t, "Recover after_stage", err)
		if len(rep.RemovedAbandonedTemps) != 1 || len(rep.CompletedPublications) != 0 {
			t.Fatalf("unexpected recovery report: %+v", rep)
		}
		if _, statErr := os.Lstat(filepath.Join(scratchRoot, "out.txt")); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("destination should not exist after staging crash: %v", statErr)
		}
		got, err := os.ReadFile(unrelated)
		testutil.FailErr(t, "read unrelated", err)
		if string(got) != "untouched" {
			t.Fatalf("unrelated file altered: %q", string(got))
		}
	})

	t.Run("crash after ready intent completes checked publication", func(t *testing.T) {
		scratchRoot := t.TempDir()
		pub := &Publisher{
			faultHook: func(stage string) error {
				if stage == "after_ready_intent" {
					return errors.New("simulated crash after ready intent")
				}
				return nil
			},
		}
		_, err := pub.Publish(ctx, PublishRequest{
			SessionID:    "sess-rec",
			InvocationID: "inv-ready-crash",
			ScratchRoot:  scratchRoot,
			Destination:  "ready.txt",
			Origin: OriginInput{
				Custody:           CustodyExternal,
				SourceURLs:        []string{"https://example.test/r"},
				ExactMappingValid: true,
			},
			Frame: func(limit int64) (FramedPayload, error) {
				return FrameText([]byte("ready-payload"), limit, false, nil)
			},
		})
		if err == nil {
			t.Fatalf("expected simulated crash error")
		}

		pub.faultHook = nil
		rep, err := pub.Recover(ctx, scratchRoot, "sess-rec")
		testutil.FailErr(t, "Recover after_ready_intent", err)
		if !slices.Equal(rep.CompletedPublications, []string{"ready.txt"}) {
			t.Fatalf("expected completed publication for ready.txt, got %+v", rep)
		}
		assess, err := pub.Provenance.Inspect(scratchRoot, "sess-rec", "ready.txt", true)
		testutil.FailErr(t, "Inspect recovered file", err)
		if !assess.Found || assess.Mutated || !assess.ExternalUntrusted || !assess.ExactMappingValid {
			t.Fatalf("recovered provenance mismatch: %+v", assess)
		}
	})

	t.Run("crash after rename binds provenance on recovery", func(t *testing.T) {
		scratchRoot := t.TempDir()
		pub := &Publisher{
			faultHook: func(stage string) error {
				if stage == "after_rename" {
					return errors.New("simulated crash after rename")
				}
				return nil
			},
		}
		_, err := pub.Publish(ctx, PublishRequest{
			SessionID:    "sess-rec",
			InvocationID: "inv-rename-crash",
			ScratchRoot:  scratchRoot,
			Destination:  "renamed.txt",
			Origin:       OriginInput{Custody: CustodyLocal, ExactMappingValid: true},
			Frame: func(limit int64) (FramedPayload, error) {
				return FrameText([]byte("renamed-payload"), limit, false, nil)
			},
		})
		if err == nil {
			t.Fatalf("expected simulated crash error")
		}

		pub.faultHook = nil
		rep, err := pub.Recover(ctx, scratchRoot, "sess-rec")
		testutil.FailErr(t, "Recover after_rename", err)
		if !slices.Equal(rep.CompletedPublications, []string{"renamed.txt"}) {
			t.Fatalf("expected completed publication for renamed.txt, got %+v", rep)
		}
		assess, err := pub.Provenance.Inspect(scratchRoot, "sess-rec", "renamed.txt", true)
		testutil.FailErr(t, "Inspect post-rename recovered file", err)
		if !assess.Found || assess.Mutated || !assess.ExactMappingValid {
			t.Fatalf("post-rename provenance mismatch: %+v", assess)
		}
	})

	t.Run("orphaned mismatched file is never served as verified content", func(t *testing.T) {
		scratchRoot := t.TempDir()
		pub := &Publisher{
			faultHook: func(stage string) error {
				if stage == "after_rename" {
					return errors.New("simulated crash after rename")
				}
				return nil
			},
		}
		_, _ = pub.Publish(ctx, PublishRequest{
			SessionID:    "sess-rec",
			InvocationID: "inv-orphan",
			ScratchRoot:  scratchRoot,
			Destination:  "orphan.txt",
			Frame: func(limit int64) (FramedPayload, error) {
				return FrameText([]byte("original"), limit, false, nil)
			},
		})
		// Replace destination with foreign bytes before recovery runs.
		testutil.FailErr(t, "replace with orphan", os.WriteFile(filepath.Join(scratchRoot, "orphan.txt"), []byte("foreign!"), 0o600))

		pub.faultHook = nil
		rep, err := pub.Recover(ctx, scratchRoot, "sess-rec")
		testutil.FailErr(t, "Recover orphan", err)
		if !slices.Equal(rep.RejectedOrphans, []string{"orphan.txt"}) || len(rep.CompletedPublications) != 0 {
			t.Fatalf("expected orphan rejection, got %+v", rep)
		}
		assess, err := pub.Provenance.Inspect(scratchRoot, "sess-rec", "orphan.txt", true)
		testutil.FailErr(t, "Inspect orphan", err)
		if assess.Found {
			t.Fatalf("orphaned file must never have verified provenance: %+v", assess)
		}
	})
}

func TestScratchCleanupRemovesWorkingCopyAndProvenance(t *testing.T) {
	stateRoot := t.TempDir()
	folders := scratch.New(stateRoot)
	dirs, err := folders.Ensure("sess-clean")
	testutil.FailErr(t, "Ensure session folders", err)

	pub := &Publisher{}
	_, err = pub.Publish(context.Background(), PublishRequest{
		SessionID:    "sess-clean",
		InvocationID: "inv-clean",
		ScratchRoot:  dirs.Scratch,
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
