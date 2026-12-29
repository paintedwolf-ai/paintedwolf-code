package watch

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestProcessOutputDoesNotCoalesceAfterReceiptMinted(t *testing.T) {
	store, _, _, owner := openTestWatchStore(t)

	receipts := map[string]string{}
	nextReceipt := 0
	store.SetMatchReceiptMint(func(_ context.Context, _ *sql.Tx, _, _, delivered string) (string, error) {
		nextReceipt++
		h := fmt.Sprintf("watch_match#%d", nextReceipt)
		receipts[h] = delivered
		return h, nil
	})

	var endCursor int64
	store.SetProcessOutputLookup(func(_ context.Context, _, handle string, since int64) (bgprocess.ProcessOutputState, error) {
		if handle != "cmd-1" {
			return bgprocess.ProcessOutputState{}, nil
		}
		return bgprocess.ProcessOutputState{
			Running:          true,
			NextCursor:       endCursor,
			HasProcessBytes:  endCursor > since,
			ProcessEndCursor: endCursor,
		}, nil
	})

	zero := int64(0)
	_, err := store.Register(t.Context(), RegisterRequest{
		Owner:      owner,
		Repeat:     true,
		Conditions: []awaitstore.Condition{{Kind: "process_output", Handle: "cmd-1", Cursor: &zero}},
	})
	testutil.FailErr(t, "register repeating process_output watch", err)

	// First burst arrives and is reserved (minting a receipt), then delivery fails.
	endCursor = 10
	testutil.FailErr(t, "notify first output burst", store.NotifyProcessOutput(t.Context(), owner.SessionID, "cmd-1"))

	firstBatch, ok, err := ReserveCollectBatch(t.Context(), store, owner, inject.WatchDestination{Key: "req-fail"})
	testutil.FailErr(t, "reserve first batch", err)
	if !ok || len(firstBatch.Matches) != 1 {
		t.Fatalf("expected 1 reserved match, got ok=%v matches=%+v", ok, firstBatch.Matches)
	}
	firstHandle := firstBatch.Matches[0].ReceiptHandle
	if firstHandle == "" {
		t.Fatal("expected receipt handle to be minted on first reservation")
	}
	testutil.FailErr(t, "release failed delivery", ReleaseCollectBatch(t.Context(), store, owner.SessionID, firstBatch.DeliveryID))

	// More output arrives while the receipted match is pending: must start a new match.
	endCursor = 25
	testutil.FailErr(t, "notify second output burst", store.NotifyProcessOutput(t.Context(), owner.SessionID, "cmd-1"))

	// A third burst while the unreceipted second match is still pending may coalesce into it.
	endCursor = 40
	testutil.FailErr(t, "notify third output burst", store.NotifyProcessOutput(t.Context(), owner.SessionID, "cmd-1"))

	retryBatch, ok, err := ReserveCollectBatch(t.Context(), store, owner, inject.WatchDestination{Key: "req-retry"})
	testutil.FailErr(t, "reserve retry batch", err)
	if !ok || len(retryBatch.Matches) != 2 {
		t.Fatalf("expected 2 matches (original receipted + coalesced new), got ok=%v count=%d", ok, len(retryBatch.Matches))
	}
	if retryBatch.Matches[0].ReceiptHandle != firstHandle {
		t.Fatalf("first match receipt handle = %q, want %q", retryBatch.Matches[0].ReceiptHandle, firstHandle)
	}
	if got, want := FormatDeliveredMatch(retryBatch.Matches[0]), receipts[firstHandle]; got != want {
		t.Fatalf("delivered message diverged from stored receipt:\n got: %s\nwant: %s", got, want)
	}
	secondHandle := retryBatch.Matches[1].ReceiptHandle
	if secondHandle == "" || secondHandle == firstHandle {
		t.Fatalf("second match should have a distinct receipt handle, got %q (first %q)", secondHandle, firstHandle)
	}
	if got, want := FormatDeliveredMatch(retryBatch.Matches[1]), receipts[secondHandle]; got != want {
		t.Fatalf("second delivered message diverged from stored receipt:\n got: %s\nwant: %s", got, want)
	}
}
