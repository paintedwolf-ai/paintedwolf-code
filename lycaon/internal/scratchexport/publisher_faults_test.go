package scratchexport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
)

// faultyFileOutcomes is the write-once outcome file store with a switchable
// persistence fault.
type faultyFileOutcomes struct {
	FileOutcomes
	fail atomic.Bool
}

func (s *faultyFileOutcomes) RecordExportOutcome(ctx context.Context, sessionID, invocationID string, outcome ExportOutcome) error {
	if s.fail.Load() {
		return errors.New("outcome store unavailable")
	}
	return s.FileOutcomes.RecordExportOutcome(ctx, sessionID, invocationID, outcome)
}

// scratchBytesOnDisk sums every regular file under the session scratch root,
// staged temps included.
func scratchBytesOnDisk(t *testing.T, root string) int64 {
	t.Helper()
	var total int64
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	testutil.FailErr(t, "walk scratch root", err)
	return total
}

func stagedEntries(t *testing.T, scratchRoot string) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(scratchRoot, filepath.FromSlash(stageSubdir)))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("read stage directory: %v", err)
	}
	return len(entries)
}

type publishFault struct {
	name         string
	crashAt      string
	cancelAt     string
	frameCancels bool
	stageENOSPC  bool
	settleFails  bool
	outcomeFails bool
	wantErr      error
	// publishes is the occurrence's terminal outcome once reconciled.
	publishes bool
	// settledBefore marks faults after quota settlement, which a restarted
	// in-memory quota does not see again.
	settledBefore bool
	// unboundStage marks a staged file left before its identity was bound;
	// recovery keeps it under a quota hold instead of deleting it.
	unboundStage bool
}

func publishFaults(crash, settleFailure error) []publishFault {
	faults := []publishFault{
		{name: "producer cancelled", frameCancels: true, wantErr: context.Canceled},
		{name: "cancel after staging", cancelAt: "after_stage", wantErr: context.Canceled},
		{name: "staging write out of space", stageENOSPC: true, wantErr: syscall.ENOSPC},
		{name: "settlement after rename fails", settleFails: true, wantErr: settleFailure},
		{name: "outcome persistence fails", outcomeFails: true, wantErr: ErrOutcomePersistence, publishes: true, settledBefore: true},
	}
	// Every crash point the publisher injects between its durable steps.
	for _, stage := range []struct {
		name                        string
		publishes, settled, unbound bool
	}{
		{name: "after_stage_replace", unbound: true},
		{name: "after_stage"},
		{name: "after_ready_intent", publishes: true},
		{name: "after_rename", publishes: true},
		{name: "after_published_intent", publishes: true, settled: true},
	} {
		faults = append(faults, publishFault{
			name: "crash " + stage.name, crashAt: stage.name, wantErr: crash,
			publishes: stage.publishes, settledBefore: stage.settled, unboundStage: stage.unbound,
		})
	}
	return faults
}

// For every fault the publisher can meet, quota always accounts for exactly the
// bytes left in scratch (before and after a restart, across repeated recovery),
// only an identity-unbound staged file outlives recovery, no failure surface
// names a host path, the write-once outcome file settles the occurrence, and a
// replay returns that outcome without running the producer again.
func TestPublisherFaultsAccountBytesOnceAndReplayWithoutRerun(t *testing.T) {
	crash := errors.New("simulated crash")
	settleFailure := errors.New("quota store unavailable")
	const sentinel = "private-host-root-sentinel"
	payload := []byte("fault-class-payload\n")
	sum := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(sum[:])
	payloadLen := int64(len(payload))

	for _, f := range publishFaults(crash, settleFailure) {
		t.Run(f.name, func(t *testing.T) {
			scratchRoot, hostMetaRoot := t.TempDir(), t.TempDir()
			const session = "sess-fault"
			outcomes := &faultyFileOutcomes{FileOutcomes: FileOutcomes{MetaRoot: func(context.Context, string) (string, error) { return hostMetaRoot, nil }}}
			outcomes.fail.Store(f.outcomeFails)
			quota := NewSessionQuota(1024)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			pub := &Publisher{Quota: quota, Outcomes: outcomes}
			if f.settleFails {
				pub.Quota = &failingSettleQuota{SessionQuota: quota, settleErr: settleFailure}
			}
			pub.faultHook = func(stage string) error {
				switch stage {
				case f.crashAt:
					return crash
				case f.cancelAt:
					cancel()
				}
				return nil
			}
			if f.stageENOSPC {
				pub.stageReplace = func(req fseffect.ReplaceRequest) (fseffect.Result, error) {
					return fseffect.Result{}, &os.PathError{Op: "write", Path: filepath.Join(req.Root, sentinel, req.Rel), Err: syscall.ENOSPC}
				}
			}
			var frameCalls atomic.Int32
			req := PublishRequest{
				SessionID:    session,
				InvocationID: "inv-fault",
				ScratchRoot:  scratchRoot,
				HostMetaRoot: hostMetaRoot,
				Destination:  "fault.txt",
				Origin:       OriginInput{Custody: CustodyLocal, SourceTool: "command_output"},
				Frame: func(limit int64) (FramedPayload, error) {
					frameCalls.Add(1)
					if f.frameCancels {
						cancel()
						return FramedPayload{}, context.Canceled
					}
					return FrameText(payload, limit, false, nil)
				},
			}
			accounted := func(q *SessionQuota) int64 { return q.Used(session) + q.Reserved(session) }
			assertNoHostPath := func(label string, err error) {
				t.Helper()
				shown := AttachExportFailure(`{"ok":true}`, req.Destination, err)
				for _, private := range []string{scratchRoot, hostMetaRoot, sentinel} {
					if strings.Contains(shown, private) {
						t.Fatalf("%s failure names a host path: %s", label, shown)
					}
				}
			}

			_, err := pub.Publish(ctx, req)
			if !errors.Is(err, f.wantErr) {
				t.Fatalf("publish err = %v, want %v", err, f.wantErr)
			}
			assertNoHostPath("delivered", err)
			if got, want := accounted(quota), scratchBytesOnDisk(t, scratchRoot); got != want {
				t.Fatalf("before restart quota accounts %d bytes, scratch holds %d", got, want)
			}

			// Restart: a fresh in-memory quota and publisher over the same files.
			outcomes.fail.Store(false)
			restarted := NewSessionQuota(1024)
			recovered := &Publisher{Quota: restarted, Outcomes: outcomes}
			for pass := range 2 {
				_, err := recovered.Recover(t.Context(), hostMetaRoot, scratchRoot, session)
				testutil.FailErr(t, "Recover", err)
				want := scratchBytesOnDisk(t, scratchRoot)
				if f.settledBefore {
					want -= payloadLen
				}
				if got := accounted(restarted); got != want {
					t.Fatalf("recovery pass %d: quota accounts %d bytes, want %d", pass+1, got, want)
				}
			}
			if staged := stagedEntries(t, scratchRoot); (staged != 0) != f.unboundStage {
				t.Fatalf("staged entries after recovery = %d, unbound stage %t", staged, f.unboundStage)
			}
			if !f.unboundStage {
				recorded, found, err := outcomes.LookupExportOutcome(t.Context(), session, req.InvocationID)
				testutil.FailErr(t, "lookup outcome", err)
				if !found || recorded.Succeeded != f.publishes {
					t.Fatalf("recorded outcome found=%t %+v, want succeeded=%t", found, recorded, f.publishes)
				}
				testutil.FailErr(t, "record contradicting outcome", outcomes.RecordExportOutcome(t.Context(), session, req.InvocationID, ExportOutcome{Destination: "other", Succeeded: !f.publishes}))
				again, _, err := outcomes.LookupExportOutcome(t.Context(), session, req.InvocationID)
				testutil.FailErr(t, "lookup outcome again", err)
				if !reflect.DeepEqual(again, recorded) {
					t.Fatalf("terminal outcome changed:\nfirst: %+v\nlater: %+v", recorded, again)
				}
			}

			receipt, err := recovered.Publish(t.Context(), req)
			if frameCalls.Load() != 1 {
				t.Fatalf("replay ran the producer again: %d calls", frameCalls.Load())
			}
			if f.publishes {
				testutil.FailErr(t, "replay", err)
				if receipt.SHA256 != wantSHA {
					t.Fatalf("replayed receipt digest %q, want %q", receipt.SHA256, wantSHA)
				}
				return
			}
			if !errors.Is(err, ErrRecordedExportFailed) {
				t.Fatalf("replay err = %v, want ErrRecordedExportFailed", err)
			}
			assertNoHostPath("replayed", err)
		})
	}
}
