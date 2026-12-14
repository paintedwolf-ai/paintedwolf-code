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

func TestSessionQuotaLifecycle(t *testing.T) {
	q := NewSessionQuota(100)
	ctx := context.Background()

	commit1, _, err := q.Reserve(ctx, "s1", 60)
	testutil.FailErr(t, "reserve 60", err)
	if avail, _ := q.Available(ctx, "s1"); avail != 40 {
		t.Fatalf("avail after reserve 60 = %d, want 40", avail)
	}

	// Exceeding remaining quota fails cleanly.
	if _, _, err := q.Reserve(ctx, "s1", 50); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("oversubscribe err = %v, want ErrQuotaExceeded", err)
	}

	// Release returns reserved bytes.
	_, release2, err := q.Reserve(ctx, "s1", 40)
	testutil.FailErr(t, "reserve 40", err)
	release2()
	if q.Reserved("s1") != 60 {
		t.Fatalf("reserved after release = %d, want 60", q.Reserved("s1"))
	}

	// Commit converts reserved into committed usage.
	commit1(55)
	if q.Used("s1") != 55 || q.Reserved("s1") != 0 {
		t.Fatalf("after commit: used=%d reserved=%d, want 55 and 0", q.Used("s1"), q.Reserved("s1"))
	}
	if avail, _ := q.Available(ctx, "s1"); avail != 45 {
		t.Fatalf("avail after commit = %d, want 45", avail)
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

func TestFrameJSONEnvelopeAndRowsEnvelope(t *testing.T) {
	// Whole envelope refusal when oversized.
	if _, err := FrameJSONEnvelope(json.RawMessage(`{"a":123456}`), 5, false, nil, nil, nil); !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("oversized envelope err = %v, want ErrRecordTooLarge", err)
	}

	// Partial JSON envelope with whole rows and explicit continuation.
	rows := []json.RawMessage{
		json.RawMessage(`{"id":1,"body":"aaaa"}`),
		json.RawMessage(`{"id":2,"body":"bbbb"}`),
		json.RawMessage(`{"id":3,"body":"cccc"}`),
		json.RawMessage(`{"id":4,"body":"dddd"}`),
	}
	builder := func(included []json.RawMessage, truncated bool, nextOffset int) (json.RawMessage, any, error) {
		env := map[string]any{
			"items": included,
		}
		var cont any
		if truncated {
			cont = map[string]any{"next_offset": nextOffset}
			env["continuation"] = cont
		}
		b, err := json.Marshal(env)
		return b, cont, err
	}

	// Choose a ceiling that fits 2 rows + continuation, but not all 4 rows.
	fullBytes, _, err := builder(rows, false, len(rows))
	testutil.FailErr(t, "build full", err)
	twoBytes, _, err := builder(rows[:2], true, 2)
	testutil.FailErr(t, "build two", err)
	if len(twoBytes) >= len(fullBytes) {
		t.Fatalf("expected 2-row envelope (%d) < full envelope (%d)", len(twoBytes), len(fullBytes))
	}

	framed, err := FrameJSONRowsEnvelope(rows, int64(len(twoBytes)+2), false, nil, 1, builder)
	testutil.FailErr(t, "FrameJSONRowsEnvelope partial", err)
	if !json.Valid(framed.Bytes) {
		t.Fatalf("emitted JSON is invalid: %s", string(framed.Bytes))
	}
	if framed.Complete || !framed.ExportTruncated || framed.Rows == nil || *framed.Rows != 2 {
		t.Fatalf("unexpected partial envelope metadata: %+v", framed)
	}
	if framed.Continuation == nil || !strings.Contains(string(framed.Bytes), `"next_offset":2`) {
		t.Fatalf("missing explicit continuation in %s", string(framed.Bytes))
	}

	// Ceiling too small for even 1 mandatory row refuses atomically.
	if _, err := FrameJSONRowsEnvelope(rows, 10, false, nil, 1, builder); !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("too-small envelope err = %v, want ErrRecordTooLarge", err)
	}
}
