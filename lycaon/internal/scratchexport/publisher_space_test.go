package scratchexport

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Exports that run together are each cut to the room the earlier ones left, so
// none is refused while there is room and the folder never exceeds its limit.
func TestConcurrentExportsShareTheRoomThatIsLeft(t *testing.T) {
	const limit, exports = 100, 6
	f := newExportFixture(t)
	pub := f.publisher(limit)
	f.put("notes.txt", strings.Repeat("n", 10))
	receipts, errs := make([]Receipt, exports), make([]error, exports)
	var wg sync.WaitGroup
	for i := range exports {
		wg.Go(func() {
			receipts[i], errs[i] = pub.Publish(t.Context(), f.request(fmt.Sprintf("inv-%d", i), fmt.Sprintf("%d.txt", i), strings.Repeat("x", 25)))
		})
	}
	wg.Wait()
	var whole, cut, refused int
	for i, err := range errs {
		switch {
		case errors.Is(err, ErrQuotaExceeded):
			refused++
		case err != nil:
			t.Fatalf("export %d: %v", i, err)
		case receipts[i].Complete:
			whole++
		default:
			cut++
		}
	}
	// 90 bytes hold three whole results and 15 bytes of a fourth.
	if whole != 3 || cut != 1 || refused != 2 {
		t.Fatalf("whole=%d cut=%d refused=%d, want 3, 1 and 2", whole, cut, refused)
	}
	room, err := pub.Quota.Available(t.Context(), f.at.scratch)
	testutil.FailErr(t, "measure room", err)
	if room != 0 {
		t.Fatalf("room = %d, want 0", room)
	}
	// Any file counts, and deleting any file makes room again.
	testutil.FailErr(t, "delete notes", os.Remove(filepath.Join(f.at.scratch, "notes.txt")))
	receipt, err := pub.Publish(t.Context(), f.request("inv-later", "later.txt", "0123456789"))
	testutil.FailErr(t, "export after a deletion", err)
	if !receipt.Complete || receipt.Bytes != 10 {
		t.Fatalf("receipt after a deletion = %+v", receipt)
	}
}

// A result that cannot be cut is refused for want of room only when room is
// what it lacks.
func TestRefusalNamesTheLimitThatBinds(t *testing.T) {
	for _, tc := range []struct {
		name         string
		quota, spill int64
		want         error
		not          error
	}{
		{name: "no room", quota: 8, spill: 1024, want: ErrQuotaExceeded},
		{name: "one file's limit", quota: 1024, spill: 8, want: ErrRecordTooLarge, not: ErrQuotaExceeded},
		{name: "no session limit", quota: 0, spill: 8, want: ErrRecordTooLarge, not: ErrQuotaExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newExportFixture(t)
			req := f.request("inv", "out.json", "")
			req.ConfiguredSpillCeiling = tc.spill
			req.Frame = func(limit int64) (FramedPayload, error) {
				return FrameJSONEnvelope([]byte(`{"value":123456}`), limit, false, nil, nil, nil)
			}
			_, err := f.publisher(tc.quota).Publish(t.Context(), req)
			if !errors.Is(err, tc.want) || tc.not != nil && errors.Is(err, tc.not) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// A caller waiting for the folder leaves as soon as it stops. It has decided
// nothing, so the same call can still export.
func TestWaitingForTheFolderEndsWithTheCaller(t *testing.T) {
	f := newExportFixture(t)
	pub := f.publisher(1024)
	unlock, err := lockFolder(t.Context(), f.at.scratch)
	testutil.FailErr(t, "hold the folder", err)
	svc := &Service{Publisher: pub}
	req := f.request("inv", "out.txt", "content")
	for name, wait := range map[string]func(context.Context) error{
		"publish": func(ctx context.Context) error { _, err := pub.Publish(ctx, req); return err },
		"recover": func(ctx context.Context) error {
			return pub.Recover(ctx, f.at.meta, f.at.scratch, testSession, allowRecovery)
		},
		"replay": func(ctx context.Context) error {
			_, _, _, err := svc.LookupReplay(ctx, testSession, "inv", f.at.scratch, f.at.meta, "out.txt", allowWrite)
			return err
		},
		"refuse": func(ctx context.Context) error { _, err := svc.Refuse(ctx, req, ErrInvalidFormat); return err },
	} {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := wait(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("%s waited with %v", name, err)
		}
	}
	if _, found := f.outcome("inv"); found || f.produced.Load() != 0 {
		t.Fatalf("a caller that never held the folder recorded=%t produced=%d", found, f.produced.Load())
	}
	unlock()
	for root := range folderLocks.byRoot {
		if strings.HasSuffix(root, filepath.Base(f.at.scratch)) {
			t.Fatalf("lock of %s left behind", root)
		}
	}
	_, err = pub.Publish(t.Context(), req)
	testutil.FailErr(t, "export afterwards", err)
}

// Overlapping calls of one invocation, and a recovery beside them, run its
// producer once and agree on the receipt; other invocations never overwrite it.
func TestOverlappingExportsSettleOnce(t *testing.T) {
	f := newExportFixture(t)
	pub := f.publisher(4096)
	same := make([]Receipt, 5)
	var wg sync.WaitGroup
	for i := range same {
		wg.Go(func() {
			var err error
			if same[i], err = pub.Publish(t.Context(), f.request("inv-same", "same.txt", "same call")); err != nil {
				t.Errorf("same invocation: %v", err)
			}
		})
		wg.Go(func() {
			if err := pub.Recover(t.Context(), f.at.meta, f.at.scratch, testSession, allowRecovery); err != nil {
				t.Errorf("recover: %v", err)
			}
		})
	}
	wg.Wait()
	for _, receipt := range same {
		if receipt.SHA256 == "" || receipt.SHA256 != same[0].SHA256 {
			t.Fatalf("receipts differ: %+v and %+v", receipt, same[0])
		}
	}
	if f.produced.Load() != 1 {
		t.Fatalf("producer ran %d times", f.produced.Load())
	}
	if _, err := pub.Publish(t.Context(), f.request("inv-other", "same.txt", "other call")); !errors.Is(err, ErrDestinationExists) {
		t.Fatalf("second export to the path = %v", err)
	}
	if content, _ := f.saved("same.txt"); content != "same call" {
		t.Fatalf("content = %q", content)
	}
}
