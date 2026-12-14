package scratchexport

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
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

func TestFrameJSONL(t *testing.T) {
	// 0 rows -> empty JSONL file.
	empty, err := FrameJSONL(nil, 1024, false, nil)
	testutil.FailErr(t, "FrameJSONL empty", err)
	if len(empty.Bytes) != 0 || !empty.Complete || empty.Rows == nil || *empty.Rows != 0 {
		t.Fatalf("unexpected empty JSONL: %+v", empty)
	}

	rows := []json.RawMessage{
		json.RawMessage(`{ "id": 1 }`),
		json.RawMessage(`{"id":2}`),
		json.RawMessage(`{"id":3}`),
	}
	// Compacted rows are `{"id":1}\n` (9 bytes) each. Limit 20 fits 2 complete rows (18 bytes).
	partial, err := FrameJSONL(rows, 20, false, nil)
	testutil.FailErr(t, "FrameJSONL partial", err)
	want := "{\"id\":1}\n{\"id\":2}\n"
	if string(partial.Bytes) != want {
		t.Fatalf("JSONL bytes = %q, want %q", string(partial.Bytes), want)
	}
	if partial.Complete || !partial.ExportTruncated || partial.Rows == nil || *partial.Rows != 2 {
		t.Fatalf("unexpected partial JSONL metadata: %+v", partial)
	}

	// First row too large -> atomic refusal.
	if _, err := FrameJSONL(rows, 5, false, nil); !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("oversized first JSONL row err = %v, want ErrRecordTooLarge", err)
	}

	// Invalid JSON row -> ErrInvalidFormat.
	if _, err := FrameJSONL([]json.RawMessage{json.RawMessage(`{bad`)}, 1024, false, nil); !errors.Is(err, ErrInvalidFormat) {
		t.Fatalf("invalid JSONL row err = %v, want ErrInvalidFormat", err)
	}
}

func TestFrameJSONEnvelopeAndBoundedRowsEnvelope(t *testing.T) {
	// Whole envelope refusal when oversized.
	if _, err := FrameJSONEnvelope(json.RawMessage(`{"a":123456}`), 5, false, nil, nil, nil); !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("oversized envelope err = %v, want ErrRecordTooLarge", err)
	}

	builder := func(included []json.RawMessage, truncated bool, nextOffset int) (json.RawMessage, any, error) {
		env := map[string]any{"items": included}
		var cont any
		if truncated {
			cont = PartialContinuation{NextOffset: nextOffset}
			env["continuation"] = cont
		}
		b, err := json.Marshal(env)
		return b, cont, err
	}

	// Zero findings produces a valid complete empty JSON envelope.
	emptyEnv, err := FrameJSONRowsEnvelope(nil, 256, RowsEnvelopeOptions{}, builder)
	testutil.FailErr(t, "zero findings JSON envelope", err)
	if !emptyEnv.Complete || emptyEnv.ExportTruncated || emptyEnv.Rows == nil || *emptyEnv.Rows != 0 || !json.Valid(emptyEnv.Bytes) {
		t.Fatalf("unexpected zero-findings envelope: %+v", emptyEnv)
	}

	// Small ceiling against a large pinned selection (2000 rows) must bound
	// candidate selection BEFORE calling build, never materializing all 2000 rows.
	large := make([]json.RawMessage, 2000)
	for i := range large {
		large[i] = json.RawMessage(`{"id":1,"body":"payload-row"}`)
	}
	maxBuiltRows := 0
	boundedBuilder := func(included []json.RawMessage, truncated bool, nextOffset int) (json.RawMessage, any, error) {
		if len(included) > maxBuiltRows {
			maxBuiltRows = len(included)
		}
		return builder(included, truncated, nextOffset)
	}
	// Nonzero StartOffset=40 must produce continuation resuming at 40 + included.
	framed, err := FrameJSONRowsEnvelope(large, 160, RowsEnvelopeOptions{
		StartOffset: 40,
		MinRows:     1,
	}, boundedBuilder)
	testutil.FailErr(t, "small ceiling over large pinned selection", err)
	if maxBuiltRows > 10 {
		t.Fatalf("builder materialized %d rows under 160-byte ceiling; expected pre-bounded prefix <= 10", maxBuiltRows)
	}
	if !json.Valid(framed.Bytes) || framed.Complete || !framed.ExportTruncated || framed.Rows == nil || *framed.Rows == 0 {
		t.Fatalf("unexpected partial framed result: %+v", framed)
	}
	cont, ok := framed.Continuation.(PartialContinuation)
	if !ok || cont.NextOffset != 40+int(*framed.Rows) {
		t.Fatalf("continuation = %#v, want NextOffset=%d", framed.Continuation, 40+int(*framed.Rows))
	}
	if !strings.Contains(string(framed.Bytes), `"next_offset":`) {
		t.Fatalf("missing continuation inside JSON payload: %s", string(framed.Bytes))
	}

	// Absent (nil) continuation on a partial envelope must be refused.
	nilContBuilder := func(included []json.RawMessage, _ bool, _ int) (json.RawMessage, any, error) {
		b, err := json.Marshal(map[string]any{"items": included})
		return b, nil, err
	}
	if _, err := FrameJSONRowsEnvelope(large[:20], 120, RowsEnvelopeOptions{MinRows: 1}, nilContBuilder); !errors.Is(err, ErrInvalidFormat) {
		t.Fatalf("absent partial continuation err = %v, want ErrInvalidFormat", err)
	}

	// Non-advancing continuation on a partial envelope must be refused.
	staleContBuilder := func(included []json.RawMessage, _ bool, _ int) (json.RawMessage, any, error) {
		cont := PartialContinuation{NextOffset: 40} // stuck at StartOffset!
		b, err := json.Marshal(map[string]any{"items": included, "continuation": cont})
		return b, cont, err
	}
	if _, err := FrameJSONRowsEnvelope(large[:20], 160, RowsEnvelopeOptions{StartOffset: 40, MinRows: 1}, staleContBuilder); !errors.Is(err, ErrInvalidFormat) {
		t.Fatalf("stale partial continuation err = %v, want ErrInvalidFormat", err)
	}

	// ExplicitLimit must never widen the caller's requested page/window.
	pageFramed, err := FrameJSONRowsEnvelope(large[:20], 4096, RowsEnvelopeOptions{
		StartOffset:   10,
		ExplicitLimit: 3,
	}, builder)
	testutil.FailErr(t, "explicit limit page", err)
	if !pageFramed.Complete || pageFramed.ExportTruncated || pageFramed.Rows == nil || *pageFramed.Rows != 3 {
		t.Fatalf("explicit page widened or truncated unexpectedly: %+v", pageFramed)
	}

	// Ceiling too small for even 1 mandatory row refuses atomically.
	if _, err := FrameJSONRowsEnvelope(large[:5], 10, RowsEnvelopeOptions{MinRows: 1}, builder); !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("too-small envelope err = %v, want ErrRecordTooLarge", err)
	}
}
