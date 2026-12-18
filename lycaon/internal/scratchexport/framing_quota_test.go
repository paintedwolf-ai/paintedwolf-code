package scratchexport

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestEffectiveCeiling(t *testing.T) {
	if got := EffectiveCeiling(0, -1, 0); got != DefaultSpillCeilingBytes {
		t.Fatalf("default ceiling = %d, want %d", got, DefaultSpillCeilingBytes)
	}
	if got := EffectiveCeiling(10<<20, 4<<20, 8<<20); got != 4<<20 {
		t.Fatalf("quota-bound ceiling = %d, want %d", got, 4<<20)
	}
	if got := EffectiveCeiling(10<<20, 12<<20, 3<<20); got != 3<<20 {
		t.Fatalf("producer-bound ceiling = %d, want %d", got, 3<<20)
	}
	if got := EffectiveCeiling(10<<20, 0, 3<<20); got != 0 {
		t.Fatalf("zero quota ceiling = %d, want 0", got)
	}
}

func TestSessionQuotaLifecycleAndIdempotentSettle(t *testing.T) {
	q := NewSessionQuota(100)
	ctx := context.Background()

	release1, err := q.Reserve(ctx, "s1", "occ-1", 60)
	testutil.FailErr(t, "reserve 60", err)
	if avail, _ := q.Available(ctx, "s1"); avail != 40 {
		t.Fatalf("avail after reserve 60 = %d, want 40", avail)
	}

	// Exceeding remaining quota fails cleanly.
	if _, err := q.Reserve(ctx, "s1", "occ-over", 50); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("oversubscribe err = %v, want ErrQuotaExceeded", err)
	}

	// Release returns reserved bytes.
	release2, err := q.Reserve(ctx, "s1", "occ-2", 40)
	testutil.FailErr(t, "reserve 40", err)
	release2()
	if q.Reserved("s1") != 60 {
		t.Fatalf("reserved after release = %d, want 60", q.Reserved("s1"))
	}

	// Settle charges exactly once; repeated Settle or late release is a no-op.
	testutil.FailErr(t, "settle occ-1 first", q.Settle(ctx, "s1", "occ-1", 55))
	testutil.FailErr(t, "settle occ-1 replay", q.Settle(ctx, "s1", "occ-1", 55))
	release1()
	if q.Used("s1") != 55 || q.Reserved("s1") != 0 {
		t.Fatalf("after idempotent settle: used=%d reserved=%d, want 55 and 0", q.Used("s1"), q.Reserved("s1"))
	}
	if avail, _ := q.Available(ctx, "s1"); avail != 45 {
		t.Fatalf("avail after settle = %d, want 45", avail)
	}
}

func TestFrameTextUTF8Boundaries(t *testing.T) {
	// "a€😀b" = 1 + 3 + 4 + 1 = 9 bytes.
	src := []byte("a€😀b")
	total := int64(len(src))

	// Limit 5 cuts inside the 4-byte emoji; must step back to "a€" (4 bytes).
	framed, err := FrameText(src, 5, false, &total)
	testutil.FailErr(t, "FrameText limit 5", err)
	if string(framed.Bytes) != "a€" || !utf8.Valid(framed.Bytes) {
		t.Fatalf("framed bytes = %q, want %q", string(framed.Bytes), "a€")
	}
	if framed.Complete || !framed.ExportTruncated || framed.ProducerTruncated {
		t.Fatalf("unexpected truncation flags: %+v", framed)
	}
	if framed.Lines == nil || *framed.Lines != 1 {
		t.Fatalf("lines = %v, want 1", framed.Lines)
	}
	if framed.OriginalTotal == nil || *framed.OriginalTotal != total {
		t.Fatalf("original total = %v, want %d", framed.OriginalTotal, total)
	}

	// Producer truncation without export truncation keeps flags distinct.
	framedProd, err := FrameText([]byte("line1\nline2\n"), 100, true, nil)
	testutil.FailErr(t, "FrameText producer truncated", err)
	if framedProd.Complete || !framedProd.ProducerTruncated || framedProd.ExportTruncated {
		t.Fatalf("unexpected producer-truncated flags: %+v", framedProd)
	}
	if framedProd.OriginalTotal != nil {
		t.Fatalf("unknown original total must stay nil, got %d", *framedProd.OriginalTotal)
	}
	if framedProd.Lines == nil || *framedProd.Lines != 2 {
		t.Fatalf("lines = %v, want 2", framedProd.Lines)
	}

	// Single multi-byte rune larger than limit refuses atomically.
	if _, err := FrameText([]byte("😀"), 2, false, nil); !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("rune exceeding limit err = %v, want ErrRecordTooLarge", err)
	}
}

func TestFrameJSONEnvelopeRefusesOversized(t *testing.T) {
	if _, err := FrameJSONEnvelope(json.RawMessage(`{"a":123456}`), 5, false, nil, nil, nil); !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("oversized envelope err = %v, want ErrRecordTooLarge", err)
	}
}
