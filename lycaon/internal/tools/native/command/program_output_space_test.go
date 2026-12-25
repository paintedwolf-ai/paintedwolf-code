package command

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/outputspace"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

type trackingSpillAdmission struct {
	mu       sync.Mutex
	reserved int64
}

func (a *trackingSpillAdmission) ReserveSpill(_ context.Context, n int64) (func(), error) {
	a.mu.Lock()
	a.reserved += n
	a.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			a.reserved -= n
			a.mu.Unlock()
		})
	}, nil
}

func (a *trackingSpillAdmission) ReserveKept(_ context.Context, _ tooloutput.KeptPart, n int64) (func(), error) {
	return a.ReserveSpill(context.Background(), n)
}

func (a *trackingSpillAdmission) ReserveProgramState(_ context.Context, n int64) (func(), error) {
	return a.ReserveSpill(context.Background(), n)
}

func (a *trackingSpillAdmission) current() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.reserved
}

func TestRetainOutcomeClosesSpillOnNonLimitOrScreenError(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name      string
		failure   error
		screenErr error
		wantText  string
	}{
		{name: "non_limit_spill_failure", failure: errors.New("db read error"), wantText: "db read error"},
		{name: "screen_error", screenErr: errors.New("screen failed"), wantText: "screen failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blobs := blobstore.Store{Root: filepath.Join(t.TempDir(), "blobs")}
			admission := &trackingSpillAdmission{}
			spill, err := tooloutput.RetainScreenedStream(ctx, tooloutput.ScreenedReader(io.NopCloser(bytes.NewReader([]byte("retained output bytes\n")))), tooloutput.StreamSpillOptions{
				Store:         blobs,
				ClaimID:       "claim-" + tc.name,
				MaximumBytes:  1 << 20,
				PreviewBytes:  1024,
				Admission:     admission,
				RetainedState: admission,
			})
			testutil.FailErr(t, "retain screened stream", err)
			if admission.current() <= 0 {
				t.Fatalf("expected active reservation before retainOutcome, got %d", admission.current())
			}
			spill.Failure = tc.failure
			got, err := retainOutcome(spill, tc.screenErr)
			if got != nil {
				t.Fatalf("retainOutcome returned spill %+v on error; want nil", got)
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("retainOutcome error = %v; want %q", err, tc.wantText)
			}
			if admission.current() != 0 {
				t.Fatalf("spill reservation leaked: %d bytes still held", admission.current())
			}
			if err := blobs.Release("claim-"+tc.name, []string{spill.Blob.Reference}); err != nil {
				t.Fatalf("blob release after spill.Close: %v", err)
			}
		})
	}
}

func TestSessionOutputsConnectsPerChatWithoutHoldingGlobalLock(t *testing.T) {
	ctx := t.Context()
	dbStore := testdbfixture.Open(t, "session-outputs")
	testdbseed.InsertProject(t, dbStore, "proj-1", t.TempDir())
	testdbseed.InsertSession(t, dbStore, "chat-a", "proj-1")
	testdbseed.InsertSession(t, dbStore, "chat-b", "proj-1")

	blobs := blobstore.Store{Root: filepath.Join(t.TempDir(), "blobs")}
	rec := invocation.NewSQLRecorder(dbStore)
	rt := &ProgramRuntime{Recorder: rec, Blobs: blobs}

	// Seed one unfinished releasing row in chat-a so chat-a's Connect invokes Remove.
	_, err := dbStore.ExecContext(ctx, `INSERT INTO invocation_receipts (id, session_id, tool_name, tool_call_id, arguments_json, status, started_at, settled_at) VALUES ('rec-a', 'chat-a', 'command', 'call-a', '{}', 'completed', '2026-01-01T00:00:00Z', '2026-01-01T00:00:01Z')`)
	testutil.FailErr(t, "seed receipt", err)
	_, err = dbStore.ExecContext(ctx, `INSERT INTO invocation_programs (id, parent_receipt_id, language_version, catalog_digest, source_digest, source_ref, state, started_at, settled_at) VALUES ('prog-a', 'rec-a', '1', 'cat', 'src', 'ref', 'completed', '2026-01-01T00:00:00Z', '2026-01-01T00:00:01Z')`)
	testutil.FailErr(t, "seed program", err)
	_, err = dbStore.ExecContext(ctx, `INSERT INTO invocation_program_outputs (id, program_id, stream, total_bytes, sha256, retained_bytes, state, created_at) VALUES ('out-a', 'prog-a', 'stdout', 100, 'abc', 100, 'releasing', '2026-01-01T00:00:00Z')`)
	testutil.FailErr(t, "seed releasing output", err)

	// Configure chat-a's space with a blocking+fail-once connect hook via a small space wrapper.
	resA := rt.sessionResources("chat-a")
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	dirA := filepath.Join(t.TempDir(), "out-a")
	dirB := filepath.Join(t.TempDir(), "out-b")

	// Start chat-a Connect in a goroutine holding resA.connectMu, simulating slow Connect.
	resA.connectMu.Lock()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		close(started)
		<-release
		resA.connectMu.Unlock()
	}()
	<-started

	// While chat-a is blocked in Connect, chat-b must not stall on ProgramRuntime.mu.
	doneB := make(chan error, 1)
	go func() {
		_, err := rt.sessionOutputs(ctx, "chat-b", dirB)
		doneB <- err
	}()
	select {
	case err := <-doneB:
		testutil.FailErr(t, "chat-b sessionOutputs while chat-a connecting", err)
	case <-time.After(3 * time.Second):
		close(release)
		wg.Wait()
		t.Fatal("chat-b sessionOutputs stalled while chat-a was connecting")
	}
	close(release)
	wg.Wait()

	// Verify failed Connect is retried on the next sessionOutputs call.
	resC := rt.sessionResources("chat-a")
	resC.space = outputspace.New(dbStore, "chat-a", outputspace.Limits{Total: 1 << 20, Result: 1 << 18, Start: 1 << 16})
	origRec := rt.Recorder
	rt.Recorder = nil
	if _, err := rt.sessionOutputs(ctx, "chat-a", dirA); err == nil {
		t.Fatal("expected sessionOutputs to fail when recorder is nil")
	}
	calls.Add(1)
	rt.Recorder = origRec
	outA, err := rt.sessionOutputs(ctx, "chat-a", dirA)
	testutil.FailErr(t, "retry chat-a sessionOutputs after failure", err)
	if outA == nil {
		t.Fatal("expected non-nil ProgramOutputRetention on retry")
	}
	// Verify out-a's unfinished releasing row was cleaned up by Connect.
	var state string
	testutil.FailErr(t, "read output state", dbStore.QueryRowContext(ctx, `SELECT state FROM invocation_program_outputs WHERE id='out-a'`).Scan(&state))
	if state != "released" {
		t.Fatalf("out-a state = %q after Connect; want released", state)
	}
	if calls.Load() != 1 {
		t.Fatalf("unexpected retry count %d", calls.Load())
	}
}
