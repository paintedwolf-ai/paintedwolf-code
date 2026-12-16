package scratchexport

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
)

func assertStageDirEmpty(t *testing.T, scratchRoot string) {
	t.Helper()
	stageDir := filepath.Join(scratchRoot, InternalDirName, "stage")
	entries, err := os.ReadDir(stageDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadDir(%q): %v", stageDir, err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected clean stage directory, found %d leftover entries", len(entries))
	}
}

func TestPublisherCancelDuringProductionCleansUpReleasesQuotaAndReplaysFailure(t *testing.T) {
	scratchRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	const fullQuota int64 = 128
	quota := NewSessionQuota(fullQuota)
	outcomes := newMemoryOutcomeStore()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var frameCalls atomic.Int32
	pub := &Publisher{
		Quota:      quota,
		Provenance: ProvenanceStore{},
		Outcomes:   outcomes,
		faultHook: func(stage string) error {
			if stage == "after_stage" {
				// Cancel after staging Replace + identity verification + staging intent write.
				cancel()
			}
			return nil
		},
	}

	req := PublishRequest{
		SessionID:    "sess-cancel-mid",
		InvocationID: "inv-cancel-mid",
		ScratchRoot:  scratchRoot,
		HostMetaRoot: hostMetaRoot,
		Destination:  "cancelled.txt",
		Origin:       OriginInput{Custody: CustodyLocal, SourceTool: "command_output"},
		Frame: func(int64) (FramedPayload, error) {
			frameCalls.Add(1)
			return FramedPayload{Format: FormatText, Bytes: []byte(strings.Repeat("x", 64)), Complete: true}, nil
		},
	}

	_, err := pub.Publish(ctx, req)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from mid-production cancel, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(scratchRoot, "cancelled.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("cancelled publish must not create destination file, stat err = %v", statErr)
	}
	assertStageDirEmpty(t, scratchRoot)

	avail, err := quota.Available(t.Context(), "sess-cancel-mid")
	testutil.FailErr(t, "quota.Available after cancel", err)
	if avail != fullQuota {
		t.Fatalf("quota available = %d, want full %d after cancellation cleanup", avail, fullQuota)
	}

	// Replay on same occurrence must return recorded failure without invoking Frame or publishing.
	_, replayErr := pub.Publish(t.Context(), req)
	if !errors.Is(replayErr, ErrRecordedExportFailed) {
		t.Fatalf("expected ErrRecordedExportFailed on replay, got %v", replayErr)
	}
	if frameCalls.Load() != 1 {
		t.Fatalf("replay re-invoked Frame: calls=%d, want 1", frameCalls.Load())
	}

	// Full quota remains usable for a subsequent unrelated export.
	pub.faultHook = nil
	okReq := req
	okReq.InvocationID = "inv-after-cancel-ok"
	okReq.Destination = "after-cancel.txt"
	okReq.Frame = func(int64) (FramedPayload, error) {
		return FramedPayload{Format: FormatText, Bytes: []byte(strings.Repeat("y", int(fullQuota))), Complete: true}, nil
	}
	rec, err := pub.Publish(t.Context(), okReq)
	testutil.FailErr(t, "subsequent full-quota publish after cancel", err)
	if rec.Bytes != fullQuota {
		t.Fatalf("subsequent publish bytes = %d, want %d", rec.Bytes, fullQuota)
	}
}

func TestPublisherCancelInsideFrameCleansUpReleasesQuotaAndReplaysWithoutRerun(t *testing.T) {
	scratchRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	const fullQuota int64 = 128
	quota := NewSessionQuota(fullQuota)
	outcomes := newMemoryOutcomeStore()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var frameCalls atomic.Int32
	pub := &Publisher{
		Quota:      quota,
		Provenance: ProvenanceStore{},
		Outcomes:   outcomes,
	}

	req := PublishRequest{
		SessionID:    "sess-cancel-frame",
		InvocationID: "inv-cancel-frame",
		ScratchRoot:  scratchRoot,
		HostMetaRoot: hostMetaRoot,
		Destination:  "cancelled-in-frame.txt",
		Origin:       OriginInput{Custody: CustodyLocal, SourceTool: "command_output"},
		Frame: func(int64) (FramedPayload, error) {
			frameCalls.Add(1)
			cancel()
			return FramedPayload{}, context.Canceled
		},
	}

	_, err := pub.Publish(ctx, req)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled when Frame cancels ctx, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(scratchRoot, "cancelled-in-frame.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("cancelled Frame publish must not create destination file, stat err = %v", statErr)
	}
	assertStageDirEmpty(t, scratchRoot)

	avail, err := quota.Available(t.Context(), "sess-cancel-frame")
	testutil.FailErr(t, "quota.Available after Frame cancel", err)
	if avail != fullQuota {
		t.Fatalf("quota available = %d, want full %d after Frame cancel", avail, fullQuota)
	}

	// Same-occurrence replay with a FRESH context must NOT rerun Frame or publish.
	_, replayErr := pub.Publish(t.Context(), req)
	if !errors.Is(replayErr, ErrRecordedExportFailed) {
		t.Fatalf("expected ErrRecordedExportFailed on fresh-ctx replay, got %v", replayErr)
	}
	if frameCalls.Load() != 1 {
		t.Fatalf("replay re-invoked Frame: calls=%d, want 1", frameCalls.Load())
	}

	// Full quota remains usable for a subsequent unrelated export.
	okReq := req
	okReq.InvocationID = "inv-after-frame-cancel-ok"
	okReq.Destination = "after-frame-cancel.txt"
	okReq.Frame = func(int64) (FramedPayload, error) {
		return FramedPayload{Format: FormatText, Bytes: []byte(strings.Repeat("v", int(fullQuota))), Complete: true}, nil
	}
	rec, err := pub.Publish(t.Context(), okReq)
	testutil.FailErr(t, "subsequent full-quota publish after Frame cancel", err)
	if rec.Bytes != fullQuota {
		t.Fatalf("subsequent publish bytes = %d, want %d", rec.Bytes, fullQuota)
	}
}

func TestPublisherStagingENOSPCWriteFailureCleansUpReleasesQuotaOmitsHostPathAndReplays(t *testing.T) {
	scratchRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	const fullQuota int64 = 128
	quota := NewSessionQuota(fullQuota)
	outcomes := newMemoryOutcomeStore()
	const privateSentinel = "private-enospc-root-sentinel"

	var frameCalls atomic.Int32
	pub := &Publisher{
		Quota:      quota,
		Provenance: ProvenanceStore{},
		Outcomes:   outcomes,
		stageReplace: func(req fseffect.ReplaceRequest) (fseffect.Result, error) {
			return fseffect.Result{}, &os.PathError{
				Op:   "write",
				Path: filepath.Join(req.Root, privateSentinel, req.Rel),
				Err:  syscall.ENOSPC,
			}
		},
	}

	req := PublishRequest{
		SessionID:    "sess-enospc",
		InvocationID: "inv-enospc-1",
		ScratchRoot:  scratchRoot,
		HostMetaRoot: hostMetaRoot,
		Destination:  "enospc.txt",
		Origin:       OriginInput{Custody: CustodyLocal, SourceTool: "command_output"},
		Frame: func(int64) (FramedPayload, error) {
			frameCalls.Add(1)
			return FramedPayload{Format: FormatText, Bytes: []byte(strings.Repeat("z", 64)), Complete: true}, nil
		},
	}

	_, err := pub.Publish(t.Context(), req)
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("expected wrapped syscall.ENOSPC, got %v", err)
	}
	if code := ErrorCode(err); code != "SCRATCH_EXPORT_FAILED" {
		t.Fatalf("ErrorCode(ENOSPC) = %q, want SCRATCH_EXPORT_FAILED", code)
	}
	safeOut := AttachExportFailure(`{"ok":true}`, "enospc.txt", err)
	if strings.Contains(safeOut, privateSentinel) || strings.Contains(safeOut, scratchRoot) {
		t.Fatalf("AttachExportFailure leaked private host path on ENOSPC: %s", safeOut)
	}
	if _, statErr := os.Stat(filepath.Join(scratchRoot, "enospc.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("ENOSPC publish must not create destination file, stat err = %v", statErr)
	}
	assertStageDirEmpty(t, scratchRoot)

	avail, err := quota.Available(t.Context(), "sess-enospc")
	testutil.FailErr(t, "quota.Available after ENOSPC", err)
	if avail != fullQuota {
		t.Fatalf("quota available = %d, want full %d after ENOSPC cleanup", avail, fullQuota)
	}

	// Replay returns recorded failure without re-executing Frame or publishing.
	_, replayErr := pub.Publish(t.Context(), req)
	if !errors.Is(replayErr, ErrRecordedExportFailed) {
		t.Fatalf("expected ErrRecordedExportFailed on ENOSPC replay, got %v", replayErr)
	}
	if frameCalls.Load() != 1 {
		t.Fatalf("replay re-invoked Frame after ENOSPC: calls=%d, want 1", frameCalls.Load())
	}

	// Clearing the injected ENOSPC allows a subsequent full-quota export to succeed.
	pub.stageReplace = nil
	okReq := req
	okReq.InvocationID = "inv-after-enospc-ok"
	okReq.Destination = "after-enospc.txt"
	okReq.Frame = func(int64) (FramedPayload, error) {
		return FramedPayload{Format: FormatText, Bytes: []byte(strings.Repeat("w", int(fullQuota))), Complete: true}, nil
	}
	rec, err := pub.Publish(t.Context(), okReq)
	testutil.FailErr(t, "subsequent full-quota publish after ENOSPC", err)
	if rec.Bytes != fullQuota {
		t.Fatalf("subsequent publish bytes = %d, want %d", rec.Bytes, fullQuota)
	}
}
