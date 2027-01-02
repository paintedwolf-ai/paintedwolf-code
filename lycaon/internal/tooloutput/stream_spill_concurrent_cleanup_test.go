package tooloutput

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/testutil"
)

type concurrentSpillAdmission func(context.Context, int64) (func(), error)

func (f concurrentSpillAdmission) NewKeptHold() KeptHold {
	return &concurrentKeptHold{admit: f}
}

type concurrentKeptHold struct {
	admit func(context.Context, int64) (func(), error)
}

func (h *concurrentKeptHold) ReserveKept(ctx context.Context, _ KeptPart, n int64) error {
	_, err := h.admit(ctx, n)
	return err
}

func (h *concurrentKeptHold) ReserveFreeKept(ctx context.Context, _ KeptPart, n int64) error {
	_, err := h.admit(ctx, n)
	return err
}

func (h *concurrentKeptHold) Settle(commit func() error) error {
	if commit != nil {
		return commit()
	}
	return nil
}

func (h *concurrentKeptHold) Close() {}

// admitRetained admits the staging reservation and hands the next one, for the
// published body, to retained.
func admitRetained(retained func() (func(), error)) concurrentSpillAdmission {
	staged := false
	return func(context.Context, int64) (func(), error) {
		if !staged {
			staged = true
			return func() {}, nil
		}
		return retained()
	}
}

type concurrentNoopMemory struct{}

func (concurrentNoopMemory) Reserve(context.Context, int64) (func(), error) { return func() {}, nil }
func (concurrentNoopMemory) ReserveProgramState(context.Context, int64) (func(), error) {
	return func() {}, nil
}

type concurrentFailingState struct {
	failAt int
	calls  int
	onAt   func() error
}

func (q *concurrentFailingState) ReserveProgramState(context.Context, int64) (func(), error) {
	q.calls++
	if q.calls == q.failAt {
		if q.onAt != nil {
			if err := q.onAt(); err != nil {
				return nil, err
			}
			return func() {}, nil
		}
		return nil, errors.New("settled preview quota exhausted")
	}
	return func() {}, nil
}

func TestRetainScreenedStreamFailedAdmissionPreservesConcurrentIdenticalSpill(t *testing.T) {
	const body = "identical concurrent output\n"
	for _, tc := range []struct {
		name             string
		failPreview      bool
		failSpillReserve bool
	}{
		{name: "preview_reservation_fails", failPreview: true},
		{name: "spill_reservation_fails", failSpillReserve: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			store := blobstore.Store{Root: root}
			bStaged := make(chan struct{})
			aDone := make(chan struct{})
			type spillResult struct {
				out *StreamSpill
				err error
			}
			bResult := make(chan spillResult, 1)

			go func() {
				out, err := RetainScreenedStream(t.Context(), ScreenedReader(io.NopCloser(bytes.NewBufferString(body))), StreamSpillOptions{
					Store:        store,
					ClaimID:      "survivor-command",
					MaximumBytes: 1024,
					PreviewBytes: 64,
					RetainedState: &concurrentFailingState{
						failAt: 3,
						onAt: func() error {
							close(bStaged)
							<-aDone
							return nil
						},
					},
					WorkingMemory: concurrentNoopMemory{},
					Admission: admitRetained(func() (func(), error) {
						return func() {}, nil
					}),
				})
				bResult <- spillResult{out: out, err: err}
			}()

			<-bStaged

			var retainedState StreamStateAdmission = concurrentNoopMemory{}
			if tc.failPreview {
				retainedState = &concurrentFailingState{failAt: 3}
			}
			admission := admitRetained(func() (func(), error) {
				if tc.failSpillReserve {
					return nil, errors.New("spill quota exhausted")
				}
				return func() {}, nil
			})
			failedOut, failedErr := RetainScreenedStream(t.Context(), ScreenedReader(io.NopCloser(bytes.NewBufferString(body))), StreamSpillOptions{
				Store:         store,
				ClaimID:       "failing-command",
				MaximumBytes:  1024,
				PreviewBytes:  64,
				RetainedState: retainedState,
				WorkingMemory: concurrentNoopMemory{},
				Admission:     admission,
			})
			close(aDone)
			if failedErr == nil && (failedOut == nil || failedOut.Failure == nil) {
				t.Fatalf("failing RetainScreenedStream = (%+v, %v), want error or failure", failedOut, failedErr)
			}
			if failedOut != nil {
				testutil.FailErr(t, "close failed spill", failedOut.Close())
			}

			gotB := <-bResult
			testutil.FailErr(t, "surviving RetainScreenedStream", gotB.err)
			if gotB.out == nil {
				t.Fatal("surviving RetainScreenedStream returned nil spill")
			}
			reader, err := gotB.out.Open(t.Context())
			testutil.FailErr(t, "open surviving spill", err)
			data, err := io.ReadAll(reader)
			testutil.FailErr(t, "read surviving spill", err)
			testutil.FailErr(t, "close surviving reader", reader.Close())
			if string(data) != body {
				t.Fatalf("surviving spill body = %q, want %q", string(data), body)
			}
			testutil.FailErr(t, "close surviving spill", gotB.out.Close())
			var leftover []string
			_ = filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
				if walkErr == nil && !info.IsDir() {
					leftover = append(leftover, path)
				}
				return nil
			})
			if len(leftover) != 0 {
				t.Fatalf("files left after surviving spill closed: %v", leftover)
			}
		})
	}
}
