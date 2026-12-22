package scratchexport

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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

func TestSessionQuotaLiveDiskAccountingDeletionRestartAndTeardown(t *testing.T) {
	ctx := t.Context()
	rootA := t.TempDir()
	rootB := t.TempDir()
	dirs := map[string]string{"sess-a": rootA, "sess-b": rootB}
	diskFn := func(_ context.Context, sessionID string) (int64, bool) {
		dir, ok := dirs[sessionID]
		if !ok {
			return 0, false
		}
		n, err := MeasureScratchDirBytes(dir)
		if err != nil {
			return 0, false
		}
		return n, true
	}

	// Pre-existing files in sess-a (40 bytes) and sess-b (30 bytes), plus a
	// private staged file under InternalDirName that must not be double-counted.
	testutil.FailErr(t, "seed sess-a", os.WriteFile(filepath.Join(rootA, "pre.txt"), make([]byte, 40), 0o600))
	testutil.FailErr(t, "seed sess-b", os.WriteFile(filepath.Join(rootB, "other.txt"), make([]byte, 30), 0o600))
	stageDir := filepath.Join(rootA, filepath.FromSlash(stageSubdir))
	testutil.FailErr(t, "mkdir stage", os.MkdirAll(stageDir, 0o700))
	testutil.FailErr(t, "seed stage tmp", os.WriteFile(filepath.Join(stageDir, "inflight.tmp"), make([]byte, 25), 0o600))

	q := NewSessionQuota(100)
	q.SetDiskUsageFunc(diskFn)

	// Existing occupied bytes are charged immediately; staged tmp is excluded.
	availA, err := q.Available(ctx, "sess-a")
	testutil.FailErr(t, "Available sess-a", err)
	if availA != 60 {
		t.Fatalf("Available(sess-a) = %d, want 60", availA)
	}
	availB, err := q.Available(ctx, "sess-b")
	testutil.FailErr(t, "Available sess-b", err)
	if availB != 70 {
		t.Fatalf("Available(sess-b) = %d, want 70", availB)
	}

	// Concurrent reservations charge occupied + reserved once under maxBytes.
	rel1, err := q.Reserve(ctx, "sess-a", "occ-1", 40)
	testutil.FailErr(t, "Reserve occ-1", err)
	if _, err := q.Reserve(ctx, "sess-a", "occ-over", 25); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("over-limit reservation err = %v, want ErrQuotaExceeded", err)
	}
	// Commit occ-1 to disk and settle.
	testutil.FailErr(t, "write occ-1", os.WriteFile(filepath.Join(rootA, "occ1.txt"), make([]byte, 40), 0o600))
	testutil.FailErr(t, "Settle occ-1", q.Settle(ctx, "sess-a", "occ-1", 40))
	rel1() // idempotent after settle
	if avail, _ := q.Available(ctx, "sess-a"); avail != 20 {
		t.Fatalf("Available after settle = %d, want 20", avail)
	}

	// Restart: fresh SessionQuota must NOT reset live charge on existing files.
	restarted := NewSessionQuota(100)
	restarted.SetDiskUsageFunc(diskFn)
	if avail, _ := restarted.Available(ctx, "sess-a"); avail != 20 {
		t.Fatalf("Available after restart = %d, want 20", avail)
	}

	// Deleting a file in sess-a reclaims bytes for sess-a without crediting sess-b.
	testutil.FailErr(t, "remove pre.txt", os.Remove(filepath.Join(rootA, "pre.txt")))
	if avail, _ := restarted.Available(ctx, "sess-a"); avail != 60 {
		t.Fatalf("Available after delete = %d, want 60", avail)
	}
	if avail, _ := restarted.Available(ctx, "sess-b"); avail != 70 {
		t.Fatalf("sess-b credited by sess-a delete: got %d, want 70", avail)
	}

	// Clearing sess-a reclaims all committed bytes for sess-a.
	testutil.FailErr(t, "remove occ1.txt", os.Remove(filepath.Join(rootA, "occ1.txt")))
	if avail, _ := restarted.Available(ctx, "sess-a"); avail != 100 {
		t.Fatalf("Available after clear = %d, want 100", avail)
	}

	// Teardown via Service.ForgetSession removes in-memory quota state cleanly.
	svc := NewService(restarted, nil)
	svc.ForgetSession("sess-a")
	if restarted.Used("sess-a") != 0 || restarted.Reserved("sess-a") != 0 {
		t.Fatalf("ForgetSession left quota state: used=%d reserved=%d", restarted.Used("sess-a"), restarted.Reserved("sess-a"))
	}
}
