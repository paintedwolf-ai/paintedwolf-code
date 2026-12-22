package scratchexport

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	diskFn := func(ctx context.Context, sessionID string) (int64, error) {
		dir, ok := dirs[sessionID]
		if !ok {
			return 0, nil
		}
		return MeasureScratchDirBytesContext(ctx, dir)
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

func TestSessionQuotaStaleScanCannotOverwriteConcurrentSettlement(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()

	scanEntered := make(chan struct{})
	releaseScan := make(chan struct{})
	var scanCalls int
	q := NewSessionQuota(100)
	q.SetDiskUsageFunc(func(ctx context.Context, _ string) (int64, error) {
		scanCalls++
		if scanCalls == 2 {
			// Simulate a slow scan that observes the empty directory BEFORE occ-2 settles.
			close(scanEntered)
			<-releaseScan
			return 0, nil
		}
		return MeasureScratchDirBytesContext(ctx, root)
	})

	// 1. First occurrence reserves 70 bytes (scan #1 sees empty dir).
	rel2, err := q.Reserve(ctx, "sess-race", "occ-2", 70)
	testutil.FailErr(t, "reserve occ-2", err)

	// 2. Distinct occurrence starts Reserve(60) and enters slow scan #2 on empty dir.
	errCh := make(chan error, 1)
	go func() {
		_, rErr := q.Reserve(ctx, "sess-race", "occ-1", 60)
		errCh <- rErr
	}()
	<-scanEntered

	// 3. While occ-1's scan is paused with snapshot=0, occ-2 writes 70 bytes and settles.
	testutil.FailErr(t, "write occ-2", os.WriteFile(filepath.Join(root, "occ2.txt"), make([]byte, 70), 0o600))
	testutil.FailErr(t, "settle occ-2", q.Settle(ctx, "sess-race", "occ-2", 70))
	rel2()

	// 4. Release occ-1's stale scan(0): epoch mismatch prevents overwriting used=70 with 0.
	close(releaseScan)
	if rErr := <-errCh; !errors.Is(rErr, ErrQuotaExceeded) {
		t.Fatalf("stale scan allowed over-admission: err = %v, want ErrQuotaExceeded", rErr)
	}
	if got := q.Used("sess-race"); got != 70 {
		t.Fatalf("Used after stale scan = %d, want 70", got)
	}

	// 5. After actual deletion, space is reclaimed under the same cap.
	testutil.FailErr(t, "delete occ-2", os.Remove(filepath.Join(root, "occ2.txt")))
	rel3, err := q.Reserve(ctx, "sess-race", "occ-3", 60)
	testutil.FailErr(t, "reserve occ-3 after deletion", err)
	rel3()
}

func TestSessionQuotaFailsClosedOnMeasurementErrorAndRespectsCancellationAndDisposal(t *testing.T) {
	ioErr := errors.New("simulated scratch stat failure")

	// 1. Failed measurement after restart or I/O error never becomes free space.
	qFail := NewSessionQuota(100)
	qFail.SetDiskUsageFunc(func(context.Context, string) (int64, error) {
		return 0, ioErr
	})
	if _, err := qFail.Available(t.Context(), "sess-err"); !errors.Is(err, ioErr) {
		t.Fatalf("Available on measurement error = %v, want %v", err, ioErr)
	}
	if _, err := qFail.Reserve(t.Context(), "sess-err", "occ-err", 10); !errors.Is(err, ioErr) {
		t.Fatalf("Reserve on measurement error = %v, want %v", err, ioErr)
	}
	// Settle still charges finalBytes locally even when disk callback is present.
	testutil.FailErr(t, "settle under disk callback", qFail.Settle(t.Context(), "sess-err", "occ-settled", 45))
	if got := qFail.Used("sess-err"); got != 45 {
		t.Fatalf("Used after Settle = %d, want 45", got)
	}

	// 2. Singleflight waiter respects cancellation and ForgetSession discards in-flight scans.
	scanStarted := make(chan struct{})
	releaseScan := make(chan struct{})
	qSync := NewSessionQuota(100)
	qSync.SetDiskUsageFunc(func(_ context.Context, _ string) (int64, error) {
		close(scanStarted)
		<-releaseScan
		return 55, nil
	})
	leaderDone := make(chan error, 1)
	go func() {
		_, err := qSync.Available(t.Context(), "sess-dispose")
		leaderDone <- err
	}()
	<-scanStarted

	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := qSync.Reserve(cancelCtx, "sess-dispose", "occ-canceled", 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter err = %v, want context.Canceled", err)
	}

	// Dispose session while leader scan is still in flight; finishing scan fails closed and leaves no tombstone.
	qSync.ForgetSession("sess-dispose")
	close(releaseScan)
	if err := <-leaderDone; !errors.Is(err, ErrScratchUnavailable) {
		t.Fatalf("disposed leader scan err = %v, want ErrScratchUnavailable", err)
	}
	if got := qSync.Used("sess-dispose"); got != 0 {
		t.Fatalf("disposed session resurrected with used=%d, want 0", got)
	}
	if len(qSync.sessions) != 0 {
		t.Fatalf("ForgetSession retained tombstone: sessions=%d", len(qSync.sessions))
	}
}

func TestSessionQuotaPendingReserveFailsClosedAfterDisposalWithoutTombstone(t *testing.T) {
	ctx := t.Context()

	// 1. Disposal while Reserve's disk scan is in flight must fail Reserve closed (never allocate against zero).
	scanEntered := make(chan struct{})
	releaseScan := make(chan struct{})
	q := NewSessionQuota(100)
	q.SetDiskUsageFunc(func(context.Context, string) (int64, error) {
		close(scanEntered)
		<-releaseScan
		return 0, nil
	})
	resErrCh := make(chan error, 1)
	go func() {
		_, err := q.Reserve(ctx, "sess-mid", "occ-mid", 50)
		resErrCh <- err
	}()
	<-scanEntered
	q.ForgetSession("sess-mid")
	close(releaseScan)
	if err := <-resErrCh; !errors.Is(err, ErrScratchUnavailable) {
		t.Fatalf("pending Reserve after mid-scan disposal err = %v, want ErrScratchUnavailable", err)
	}
	if q.Reserved("sess-mid") != 0 || q.Used("sess-mid") != 0 || len(q.sessions) != 0 {
		t.Fatalf("disposed session leaked or allocated: reserved=%d used=%d sessions=%d", q.Reserved("sess-mid"), q.Used("sess-mid"), len(q.sessions))
	}

	// 2. Disposal in the gap AFTER refreshDiskUsed returns and BEFORE Reserve locks for admission
	// must also fail closed without allocating against zero.
	qGap := NewSessionQuota(100)
	qGap.SetDiskUsageFunc(func(context.Context, string) (int64, error) {
		return 20, nil
	})
	qGap.afterRefreshHook = func(sessionID string) {
		qGap.ForgetSession(sessionID)
	}
	if _, err := qGap.Reserve(ctx, "sess-gap", "occ-gap", 50); !errors.Is(err, ErrScratchUnavailable) {
		t.Fatalf("Reserve after post-refresh disposal gap err = %v, want ErrScratchUnavailable", err)
	}
	if qGap.Reserved("sess-gap") != 0 || qGap.Used("sess-gap") != 0 || len(qGap.sessions) != 0 {
		t.Fatalf("post-refresh disposed session leaked or allocated: reserved=%d used=%d sessions=%d", qGap.Reserved("sess-gap"), qGap.Used("sess-gap"), len(qGap.sessions))
	}
}

func TestSessionQuotaWaiterObservesCoherentColdRetryAdmission(t *testing.T) {
	ctx := t.Context()
	scan1Entered := make(chan struct{})
	releaseScan1 := make(chan struct{})
	scan2Entered := make(chan struct{})
	releaseScan2 := make(chan struct{})

	var calls int
	q := NewSessionQuota(100)
	q.SetDiskUsageFunc(func(context.Context, string) (int64, error) {
		calls++
		switch calls {
		case 1:
			close(scan1Entered)
			<-releaseScan1
			return 0, nil
		case 2:
			close(scan2Entered)
			<-releaseScan2
			return 70, nil
		default:
			return 70, nil
		}
	})

	leaderErr := make(chan error, 1)
	go func() {
		_, err := q.Reserve(ctx, "sess-cold", "occ-leader", 40)
		leaderErr <- err
	}()
	<-scan1Entered

	// Waiter joins the active cold scan.
	waiterJoined := make(chan struct{})
	q.beforeWaitHook = func(_ string, attempt int) {
		if attempt == 0 {
			close(waiterJoined)
		}
	}
	waiterErr := make(chan error, 1)
	go func() {
		_, err := q.Reserve(ctx, "sess-cold", "occ-waiter", 40)
		waiterErr <- err
	}()
	<-waiterJoined
	// Trigger a concurrent settlement (70B) while scan #1 is still paused so leader must cold-retry.
	testutil.FailErr(t, "concurrent settle 70B", q.Settle(ctx, "sess-cold", "occ-ext", 70))

	// Release scan #1 (stale 0B). Leader keeps scan.done open and enters scan #2.
	close(releaseScan1)
	<-scan2Entered

	// Waiter MUST still be blocked until replacement scan #2 completes (never waking early with nil).
	select {
	case err := <-waiterErr:
		t.Fatalf("waiter woke prematurely before cold-retry replacement scan finished: err=%v", err)
	default:
	}

	// Release scan #2 (coherent 70B). Both leader and waiter must see 70B used and reject 40B > 30B avail.
	close(releaseScan2)
	if err := <-leaderErr; !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("leader Reserve(40) after coherent 70B cold retry = %v, want ErrQuotaExceeded", err)
	}
	if err := <-waiterErr; !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("waiter Reserve(40) after coherent 70B cold retry = %v, want ErrQuotaExceeded", err)
	}
	if q.Reserved("sess-cold") != 0 || q.Used("sess-cold") != 70 {
		t.Fatalf("unexpected state after rejected admissions: reserved=%d used=%d", q.Reserved("sess-cold"), q.Used("sess-cold"))
	}
}

func TestSessionQuotaTwoCanceledLeadersFailClosedForLiveWaiter(t *testing.T) {
	scan1Entered := make(chan struct{})
	releaseScan1 := make(chan struct{})
	scan2Entered := make(chan struct{})
	releaseScan2 := make(chan struct{})
	leader2Started := make(chan struct{})

	var calls int
	q := NewSessionQuota(100)
	q.SetDiskUsageFunc(func(ctx context.Context, _ string) (int64, error) {
		calls++
		switch calls {
		case 1:
			close(scan1Entered)
			<-releaseScan1
			return 0, ctx.Err()
		case 2:
			close(scan2Entered)
			<-releaseScan2
			return 0, ctx.Err()
		default:
			t.Errorf("unexpected third scan call %d", calls)
			return 0, errors.New("unexpected scan")
		}
	})

	// Synchronize waiter joining scan #1 (attempt 0) and scan #2 (attempt 1) deterministically.
	waiterJoined1 := make(chan struct{})
	waiterJoined2 := make(chan struct{})
	q.beforeWaitHook = func(_ string, attempt int) {
		switch attempt {
		case 0:
			close(waiterJoined1)
		case 1:
			close(waiterJoined2)
		}
	}
	// Hold waiter between attempt 0 and attempt 1 until leader #2 has installed scan #2.
	q.afterWaitHook = func(_ string, attempt int) {
		if attempt == 0 {
			<-leader2Started
		}
	}

	ctx1, cancel1 := context.WithCancel(t.Context())
	leader1Err := make(chan error, 1)
	go func() {
		_, err := q.Reserve(ctx1, "sess-cancel2", "occ-l1", 40)
		leader1Err <- err
	}()
	<-scan1Entered

	// Live waiter joins leader #1's scan.
	waiterErr := make(chan error, 1)
	go func() {
		_, err := q.Reserve(t.Context(), "sess-cancel2", "occ-waiter", 40)
		waiterErr <- err
	}()
	<-waiterJoined1
	cancel1()
	close(releaseScan1)
	if err := <-leader1Err; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader1 err = %v, want context.Canceled", err)
	}

	// Start leader #2 so it installs scan #2 before waiter retries attempt 1.
	ctx2, cancel2 := context.WithCancel(t.Context())
	leader2Err := make(chan error, 1)
	go func() {
		_, err := q.Reserve(ctx2, "sess-cancel2", "occ-l2", 40)
		leader2Err <- err
	}()
	<-scan2Entered
	close(leader2Started)
	<-waiterJoined2

	cancel2()
	close(releaseScan2)
	if err := <-leader2Err; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader2 err = %v, want context.Canceled", err)
	}

	// Waiter observed two canceled leaders and must fail closed (NEVER fall through to nil or allocate).
	if err := <-waiterErr; !errors.Is(err, ErrScratchUnavailable) {
		t.Fatalf("live waiter after two canceled leaders err = %v, want ErrScratchUnavailable", err)
	}
	if q.Reserved("sess-cancel2") != 0 {
		t.Fatalf("unmeasured waiter admitted reservation: reserved=%d", q.Reserved("sess-cancel2"))
	}
}

func TestPublisherConcurrentDistinctExportsEnforceSharedQuotaCap(t *testing.T) {
	ctx := t.Context()
	scratchRoot := t.TempDir()
	metaRoot := t.TempDir()

	makePublisher := func() (*Publisher, *SessionQuota) {
		q := NewSessionQuota(100)
		q.SetDiskUsageFunc(func(ctx context.Context, _ string) (int64, error) {
			return MeasureScratchDirBytesContext(ctx, scratchRoot)
		})
		return &Publisher{
			Quota:      q,
			Provenance: ProvenanceStore{},
			Outcomes:   FileOutcomes{MetaRoot: func(context.Context, string) (string, error) { return metaRoot, nil }},
		}, q
	}

	pub, _ := makePublisher()
	payload := strings.Repeat("x", 60)
	frame60 := func(int64) (FramedPayload, error) {
		return FramedPayload{Format: FormatText, Bytes: []byte(payload), Complete: true}, nil
	}

	// Launch two concurrent distinct occurrences (60 bytes each) under a 100-byte cap.
	start := make(chan struct{})
	type result struct {
		dest string
		err  error
	}
	resCh := make(chan result, 2)
	var wg sync.WaitGroup
	for _, tc := range []struct {
		invID string
		dest  string
	}{
		{invID: "inv-conc-a", dest: "a.txt"},
		{invID: "inv-conc-b", dest: "b.txt"},
	} {
		wg.Add(1)
		go func(invID, dest string) {
			defer wg.Done()
			<-start
			_, err := pub.Publish(ctx, PublishRequest{
				SessionID:              "sess-conc",
				InvocationID:           invID,
				ScratchRoot:            scratchRoot,
				HostMetaRoot:           metaRoot,
				Destination:            dest,
				ConfiguredSpillCeiling: 100,
				Origin:                 OriginInput{Custody: CustodyMixed, SourceTool: "test"},
				Frame:                  frame60,
			})
			resCh <- result{dest: dest, err: err}
		}(tc.invID, tc.dest)
	}
	close(start)
	wg.Wait()
	close(resCh)

	var succeededDest string
	var successes, quotaRejects int
	for r := range resCh {
		switch {
		case r.err == nil:
			successes++
			succeededDest = r.dest
		case errors.Is(r.err, ErrQuotaExceeded):
			quotaRejects++
		default:
			t.Fatalf("unexpected publish error for %s: %v", r.dest, r.err)
		}
	}
	if successes != 1 || quotaRejects != 1 {
		t.Fatalf("concurrent distinct exports under 100B cap: successes=%d quotaRejects=%d, want 1 and 1", successes, quotaRejects)
	}

	// Simulate restart: fresh publisher still sees the 60-byte published file and rejects another 60-byte export.
	restartedPub, _ := makePublisher()
	if _, err := restartedPub.Publish(ctx, PublishRequest{
		SessionID:              "sess-conc",
		InvocationID:           "inv-after-restart-over",
		ScratchRoot:            scratchRoot,
		HostMetaRoot:           metaRoot,
		Destination:            "c.txt",
		ConfiguredSpillCeiling: 100,
		Origin:                 OriginInput{Custody: CustodyMixed, SourceTool: "test"},
		Frame:                  frame60,
	}); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("post-restart over-cap publish err = %v, want ErrQuotaExceeded", err)
	}

	// Delete the published file and restart again: reclaimed space admits a new 60-byte export under the same cap.
	testutil.FailErr(t, "delete published file", os.Remove(filepath.Join(scratchRoot, succeededDest)))
	reclaimedPub, _ := makePublisher()
	if _, err := reclaimedPub.Publish(ctx, PublishRequest{
		SessionID:              "sess-conc",
		InvocationID:           "inv-after-delete-ok",
		ScratchRoot:            scratchRoot,
		HostMetaRoot:           metaRoot,
		Destination:            "d.txt",
		ConfiguredSpillCeiling: 100,
		Origin:                 OriginInput{Custody: CustodyMixed, SourceTool: "test"},
		Frame:                  frame60,
	}); err != nil {
		t.Fatalf("post-delete/restart publish failed: %v", err)
	}
}
