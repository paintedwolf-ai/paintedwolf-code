package watchdiag

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/debugpaths"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDisabledByDefaultHasZeroSideEffects(t *testing.T) {
	t.Setenv("LYCAON_DEV_WATCH_DIAGNOSTICS", "")
	t.Setenv(debugpaths.FullDebugEnv, "")
	outFile := filepath.Join(t.TempDir(), "watch-diagnostics.jsonl")
	t.Setenv("LYCAON_DEV_WATCH_DIAGNOSTICS_FILE", outFile)
	Close()
	t.Cleanup(Close)

	if Enabled() {
		t.Fatal("expected dev watch diagnostics disabled by default")
	}
	base := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	obs := cleanWatchObservation(base)
	obs.PublicationPhases = nil
	if Observe(obs) {
		t.Fatal("expected Observe to return false when disabled")
	}
	if rep := DefaultObserver().reportSnapshot(); rep.TotalFindings != 0 || len(rep.Findings) != 0 {
		t.Fatalf("expected empty report when disabled, got %+v", rep)
	}
	if _, err := os.Stat(outFile); !os.IsNotExist(err) {
		t.Fatalf("expected no diagnostics file when disabled, stat err=%v", err)
	}
}

func TestDeduplicatesAndBoundsLocalReport(t *testing.T) {
	base := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	obs := NewObserver(Config{
		Enabled:        true,
		QueueCapacity:  32,
		ReportCapacity: 3,
		Now:            func() time.Time { return base },
	})

	// Submit the same contradiction 3 times -> deduplicated to 1.
	dup := cleanWatchObservation(base)
	dup.WatchID = "watch-dup"
	dup.Deliveries[0].WatchID = "watch-dup"
	dup.Deliveries[0].RoutedSessionID = "99999999-8888-7777-6666-555555555555"
	obs.Submit(dup)
	obs.Submit(dup)
	obs.Submit(dup)

	// Submit 4 distinct watch contradictions so report cap (3) evicts oldest.
	for i := 0; i < 4; i++ {
		distinct := cleanWatchObservation(base)
		id := fmt.Sprintf("watch-cap-%d", i)
		distinct.WatchID = id
		distinct.Deliveries[0].WatchID = id
		distinct.Deliveries[0].RoutedSessionID = "99999999-8888-7777-6666-555555555555"
		obs.Submit(distinct)
	}
	obs.Close()

	rep := obs.reportSnapshot()
	if rep.Capacity != 3 {
		t.Fatalf("report capacity = %d, want 3", rep.Capacity)
	}
	if rep.TotalFindings != 3 || len(rep.Findings) != 3 {
		t.Fatalf("expected bounded report of 3 findings, got total=%d len=%d", rep.TotalFindings, len(rep.Findings))
	}
	if rep.DeduplicatedCount != 2 {
		t.Fatalf("deduplicated_count = %d, want 2", rep.DeduplicatedCount)
	}
	if rep.EvictedCount != 2 {
		t.Fatalf("evicted_count = %d, want 2", rep.EvictedCount)
	}
	if rep.Findings[0].WatchID != "watch-cap-1" || rep.Findings[2].WatchID != "watch-cap-3" {
		t.Fatalf("expected newest 3 findings retained, got %q..%q", rep.Findings[0].WatchID, rep.Findings[2].WatchID)
	}
}

func TestBoundedQueueOverflowRecordsDropsWithoutBlocking(t *testing.T) {
	base := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	gate := make(chan struct{})
	var closeGateOnce sync.Once
	closeGate := func() { closeGateOnce.Do(func() { close(gate) }) }
	firstEntered := make(chan struct{})
	var mu sync.Mutex
	var got []Finding

	obs := NewObserver(Config{
		Enabled:       true,
		QueueCapacity: 2,
		Now:           func() time.Time { return base },
		Sink: func(f Finding) {
			if f.RuleID == RuleTerminalDeliveryBeforeReport {
				select {
				case <-firstEntered:
				default:
					close(firstEntered)
				}
				<-gate
			}
			mu.Lock()
			got = append(got, f)
			mu.Unlock()
		},
	})
	t.Cleanup(func() {
		closeGate()
		obs.Close()
	})

	bad := cleanWatchObservation(base)
	bad.PublicationPhases = nil

	if !obs.Submit(bad) {
		t.Fatal("first submit should enqueue")
	}
	<-firstEntered

	dropped := 0
	for i := 0; i < 10; i++ {
		if !obs.Submit(bad) {
			dropped++
		}
	}
	if dropped == 0 {
		t.Fatal("expected bounded queue to drop observations under saturation")
	}

	closeGate()
	obs.Close()

	if stats := obs.stats(); stats.Dropped != int64(dropped) {
		t.Fatalf("stats.Dropped = %d, want %d", stats.Dropped, dropped)
	}

	mu.Lock()
	defer mu.Unlock()
	sawOverflow := false
	for _, f := range got {
		if f.RuleID == RuleCaptureOverflow && f.Disposition == DispositionOverflow && f.DroppedCount == int64(dropped) {
			sawOverflow = true
		}
	}
	if !sawOverflow {
		t.Fatalf("expected capture_overflow finding with dropped_count=%d, got %+v", dropped, got)
	}
}

func TestSubmitTaskOverflowPerformsZeroFetchesAndErrorsEmitObservationLoss(t *testing.T) {
	base := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	block := make(chan struct{})
	var closeBlockOnce sync.Once
	closeBlock := func() { closeBlockOnce.Do(func() { close(block) }) }
	entered := make(chan struct{})

	obs := NewObserver(Config{Enabled: true, QueueCapacity: 1})
	t.Cleanup(func() {
		closeBlock()
		obs.Close()
	})

	if !obs.SubmitTask(Task{
		WatchID: "watch-blocker",
		Fetch: func(ctx context.Context) (Observation, error) {
			close(entered)
			select {
			case <-block:
			case <-ctx.Done():
			}
			return cleanWatchObservation(base), nil
		},
	}) {
		t.Fatal("blocker task should enqueue")
	}
	<-entered

	// Fill capacity=1 with a failing fetch task.
	if !obs.SubmitTask(Task{
		SessionID: "11111111-2222-3333-4444-555555555555",
		WatchID:   "watch-err",
		Handle:    "bg-err",
		Fetch: func(context.Context) (Observation, error) {
			return Observation{}, errors.New("store read failed")
		},
	}) {
		t.Fatal("error task should fill queue")
	}

	var overflowFetches atomic.Int64
	for i := 0; i < 4; i++ {
		if obs.SubmitTask(Task{
			WatchID: "watch-overflow",
			Fetch: func(context.Context) (Observation, error) {
				overflowFetches.Add(1)
				return cleanWatchObservation(base), nil
			},
		}) {
			t.Fatal("expected task to drop while queue is full")
		}
	}
	closeBlock()
	obs.Close()

	if overflowFetches.Load() != 0 {
		t.Fatalf("expected 0 fetches for dropped tasks, got %d", overflowFetches.Load())
	}
	rep := obs.reportSnapshot()
	sawLoss := false
	for _, f := range rep.Findings {
		if f.RuleID == RuleObservationLoss && f.Disposition == DispositionIncomplete && f.WatchID == "watch-err" {
			sawLoss = true
		}
	}
	if !sawLoss {
		t.Fatalf("expected observation_loss finding in local report, got %+v", rep.Findings)
	}
}

func TestRedactionScrubsSecretsAndDigestsPaths(t *testing.T) {
	const bearer = "Bearer sk-ant-api03-verysecretvalue1234567890"
	const apiKey = "OPENAI_API_KEY=sk-1234567890abcdef1234567890"
	const pathCanary = "/Users/dev/secret_workspace_canary/internal/private_watch.go"

	digest := DigestReference("/Users/dev/secret_workspace_canary", "internal/private_watch.go")
	if !strings.HasPrefix(digest, "ref:") || len(digest) != 16 || strings.Contains(digest, "secret") {
		t.Fatalf("unexpected digest format: %q", digest)
	}

	outFile := filepath.Join(t.TempDir(), "watch-diagnostics.jsonl")
	t.Setenv("LYCAON_DEV_WATCH_DIAGNOSTICS", "1")
	t.Setenv("LYCAON_DEV_WATCH_DIAGNOSTICS_FILE", outFile)
	Close()
	t.Cleanup(Close)

	base := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	obs := cleanWatchObservation(base)
	obs.PublicationPhases = nil
	obs.Deliveries[0].EvidenceRef = pathCanary
	obs.Deliveries[0].Handle = "handle?" + bearer + "&" + apiKey
	if !Observe(obs) {
		t.Fatal("expected Observe to accept observation when enabled")
	}
	Close()

	raw, err := os.ReadFile(outFile)
	testutil.FailErr(t, "read watch diagnostics jsonl", err)
	body := string(raw)
	for _, forbidden := range []string{"sk-ant-api03", "sk-1234567890abcdef", "secret_workspace_canary", "private_watch.go"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("watch diagnostics output leaked %q: %s", forbidden, body)
		}
	}
	var decoded Finding
	lines := strings.Split(strings.TrimSpace(body), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 finding line, got %d: %s", len(lines), body)
	}
	testutil.FailErr(t, "decode watch finding jsonl", json.Unmarshal([]byte(lines[0]), &decoded))
	if decoded.RuleID != RuleTerminalDeliveryBeforeReport || decoded.Disposition != DispositionContradiction {
		t.Fatalf("unexpected decoded finding: %+v", decoded)
	}
}

type workloadCounts struct {
	deliveriesCommitted    int
	presentationsCommitted int
	turnsAdmitted          int
	turnsBlockedByStop     int
	workUnitsExecuted      int
}

func runSyntheticWatchWorkload(base time.Time, diagEnabled bool) (workloadCounts, Stats, LocalReport) {
	obs := NewObserver(Config{
		Enabled:        diagEnabled,
		QueueCapacity:  16,
		ReportCapacity: 16,
		Now:            func() time.Time { return base },
	})
	defer obs.Close()

	var counts workloadCounts
	const stopEpoch int64 = 3
	for i := 0; i < 6; i++ {
		counts.workUnitsExecuted++
		snapshot := cleanWatchObservation(base)
		snapshot.WatchID = fmt.Sprintf("watch-parity-%d", i)
		snapshot.Deliveries[0].WatchID = snapshot.WatchID
		snapshot.Presentations[0].WatchID = snapshot.WatchID
		snapshot.StopFence.StopEpoch = stopEpoch

		// Product decision: admit watch turn only strictly before Stop fence.
		turnEpoch := int64(i + 1)
		if turnEpoch < stopEpoch {
			counts.deliveriesCommitted++
			counts.presentationsCommitted++
			counts.turnsAdmitted++
			snapshot.AdmittedTurns[0].StopEpoch = turnEpoch
			snapshot.AdmittedTurns[0].Admitted = true
		} else {
			counts.turnsBlockedByStop++
			snapshot.AdmittedTurns[0].StopEpoch = turnEpoch
			snapshot.AdmittedTurns[0].Admitted = false
		}
		obs.Submit(snapshot)
	}
	obs.Close()
	return counts, obs.stats(), obs.reportSnapshot()
}

func TestEnabledAndDisabledParityByCount(t *testing.T) {
	base := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	disabledCounts, disabledStats, disabledReport := runSyntheticWatchWorkload(base, false)
	enabledCounts, enabledStats, enabledReport := runSyntheticWatchWorkload(base, true)

	if disabledCounts != enabledCounts {
		t.Fatalf("enabled vs disabled parity mismatch: disabled=%+v enabled=%+v", disabledCounts, enabledCounts)
	}
	if disabledStats.Enqueued != 0 || enabledStats.Enqueued != int64(enabledCounts.workUnitsExecuted) {
		t.Fatalf("observer enqueue stats mismatch: disabled=%+v enabled=%+v", disabledStats, enabledStats)
	}
	if disabledReport.TotalFindings != 0 || enabledReport.TotalFindings != 0 {
		t.Fatalf("expected 0 findings on clean parity workload, disabled=%+v enabled=%+v", disabledReport, enabledReport)
	}
}

func TestCrossObservationDeliveryBeforeReportJoinedBySessionAndOccurrence(t *testing.T) {
	base := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	const (
		sessA = "11111111-2222-3333-4444-555555555555"
		sessB = "66666666-7777-8888-9999-000000000000"
		occ1  = "occ-real-1"
		occ2  = "occ-real-2"
	)

	makeDeliveryObs := func(sess, occ string, committedAt time.Time) Observation {
		// Matches real watch/diagnostics_hooks.go output: Committed=true,
		// Terminal=false, RequiresReport=false, no PublicationPhases.
		return Observation{
			SessionID:   sess,
			WatchID:     "watch-real",
			Handle:      "bg-1",
			ClockDomain: ClockDomainSystem,
			Deliveries: []DeliveryFact{{
				DeliveryID:      "del-" + occ,
				WatchID:         "watch-real",
				Handle:          "bg-1",
				OccurrenceID:    occ,
				OwnerSessionID:  sess,
				RoutedSessionID: sess,
				Committed:       true,
				CommittedAt:     committedAt,
				ClockDomain:     ClockDomainSystem,
			}},
		}
	}
	makePubObs := func(sess, occ string, recordedAt time.Time) Observation {
		// Matches real session/processcontrol/wake.go output: only PublicationPhases.
		return Observation{
			SessionID:   sess,
			Handle:      "bg-1",
			ClockDomain: ClockDomainSystem,
			PublicationPhases: []PublicationPhaseFact{{
				SessionID:    sess,
				Handle:       "bg-1",
				OccurrenceID: occ,
				Phase:        PhaseProcessReportPublished,
				RecordedAt:   recordedAt,
				ClockDomain:  ClockDomainSystem,
			}},
		}
	}

	for _, deliveryFirst := range []bool{true, false} {
		name := "publication_then_delivery"
		if deliveryFirst {
			name = "delivery_then_publication"
		}
		t.Run("premature_"+name, func(t *testing.T) {
			obs := NewObserver(Config{Enabled: true, QueueCapacity: 8, ReportCapacity: 8, Now: func() time.Time { return base }})
			del := makeDeliveryObs(sessA, occ1, base)
			pub := makePubObs(sessA, occ1, base.Add(2*time.Second))
			if deliveryFirst {
				obs.Submit(del)
				obs.Submit(pub)
			} else {
				obs.Submit(pub)
				obs.Submit(del)
			}
			obs.Close()
			rep := obs.reportSnapshot()
			if rep.TotalFindings != 1 || rep.Findings[0].RuleID != RuleTerminalDeliveryBeforeReport ||
				rep.Findings[0].Disposition != DispositionContradiction ||
				rep.Findings[0].Reason != "terminal_delivery_committed_before_report_published" {
				t.Fatalf("expected premature delivery contradiction, got %+v", rep.Findings)
			}
		})
	}

	t.Run("clean_order_produces_no_finding", func(t *testing.T) {
		obs := NewObserver(Config{Enabled: true, QueueCapacity: 8, ReportCapacity: 8, Now: func() time.Time { return base }})
		obs.Submit(makeDeliveryObs(sessA, occ1, base.Add(2*time.Second)))
		obs.Submit(makePubObs(sessA, occ1, base))
		obs.Close()
		if rep := obs.reportSnapshot(); rep.TotalFindings != 0 {
			t.Fatalf("expected 0 findings for clean order, got %+v", rep.Findings)
		}
	})

	t.Run("missing_publication_is_unknown_not_a_fault", func(t *testing.T) {
		obs := NewObserver(Config{Enabled: true, QueueCapacity: 8, ReportCapacity: 8, Now: func() time.Time { return base }})
		obs.Submit(makeDeliveryObs(sessA, occ1, base))
		obs.Close()
		if rep := obs.reportSnapshot(); rep.TotalFindings != 0 {
			t.Fatalf("missing publication for real delivery must stay unknown, got %+v", rep.Findings)
		}
	})

	t.Run("other_session_or_occurrence_does_not_join", func(t *testing.T) {
		obs := NewObserver(Config{Enabled: true, QueueCapacity: 8, ReportCapacity: 8, Now: func() time.Time { return base }})
		obs.Submit(makeDeliveryObs(sessA, occ1, base))
		obs.Submit(makePubObs(sessB, occ1, base.Add(2*time.Second)))
		obs.Submit(makePubObs(sessA, occ2, base.Add(2*time.Second)))
		obs.Close()
		if rep := obs.reportSnapshot(); rep.TotalFindings != 0 {
			t.Fatalf("unrelated session/occurrence must not join, got %+v", rep.Findings)
		}
	})
}

func TestFenceRulesSequenceVsTimeAndEqualEpochs(t *testing.T) {
	base := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	t.Run("sequence_precedence_overrides_timestamps", func(t *testing.T) {
		// CommittedSeq < RecordedSeq flags contradiction even when CommittedAt is later.
		prematureBySeq := cleanWatchObservation(base)
		prematureBySeq.Deliveries[0].CommittedSeq = 5
		prematureBySeq.Deliveries[0].CommittedAt = base.Add(10 * time.Second)
		prematureBySeq.PublicationPhases[0].RecordedSeq = 6
		prematureBySeq.PublicationPhases[0].RecordedAt = base
		if f, ok := checkTerminalDeliveryBeforeReport(prematureBySeq, base); !ok || f.RuleID != RuleTerminalDeliveryBeforeReport {
			t.Fatalf("expected contradiction when CommittedSeq < RecordedSeq, got ok=%t f=%+v", ok, f)
		}

		// CommittedSeq >= RecordedSeq passes even when CommittedAt is earlier.
		orderedBySeq := cleanWatchObservation(base)
		orderedBySeq.Deliveries[0].CommittedSeq = 6
		orderedBySeq.Deliveries[0].CommittedAt = base
		orderedBySeq.PublicationPhases[0].RecordedSeq = 6
		orderedBySeq.PublicationPhases[0].RecordedAt = base.Add(10 * time.Second)
		if f, ok := checkTerminalDeliveryBeforeReport(orderedBySeq, base); ok {
			t.Fatalf("expected no finding when CommittedSeq >= RecordedSeq, got %+v", f)
		}
	})

	t.Run("equal_stop_epoch_triggers_fence_contradiction", func(t *testing.T) {
		equalEpoch := cleanWatchObservation(base)
		equalEpoch.StopFence.StopEpoch = 4
		equalEpoch.StopFence.StoppedAt = base.Add(10 * time.Second)
		equalEpoch.AdmittedTurns[0].StopEpoch = 4
		equalEpoch.AdmittedTurns[0].AdmittedAt = base
		equalEpoch.AdmittedTurns[0].Admitted = true
		f, ok := checkWatchTurnPastStopFence(equalEpoch, base)
		if !ok || f.RuleID != RuleWatchTurnPastStopFence || f.Reason != "watch_turn_admitted_at_or_after_stop_epoch" {
			t.Fatalf("equal stop epoch must flag fence contradiction, got ok=%t f=%+v", ok, f)
		}

		priorEpoch := cleanWatchObservation(base)
		priorEpoch.StopFence.StopEpoch = 4
		priorEpoch.StopFence.StoppedAt = base.Add(10 * time.Second)
		priorEpoch.AdmittedTurns[0].StopEpoch = 3
		priorEpoch.AdmittedTurns[0].AdmittedAt = base
		priorEpoch.AdmittedTurns[0].Admitted = true
		if f, ok := checkWatchTurnPastStopFence(priorEpoch, base); ok {
			t.Fatalf("prior stop epoch must not flag contradiction, got %+v", f)
		}
	})
}

// Stats returns the current enqueued, dropped, emitted, deduplicated, and
// evicted counts.
func (o *Observer) stats() Stats {
	if o == nil {
		return Stats{}
	}
	return Stats{
		Enqueued:     o.enqueued.Load(),
		Dropped:      o.dropped.Load(),
		Emitted:      o.emitted.Load(),
		Deduplicated: o.deduplicated.Load(),
		Evicted:      o.evicted.Load(),
	}
}

// Report returns a bounded, deduplicated snapshot of retained local findings.
func (o *Observer) reportSnapshot() LocalReport {
	if o == nil || !o.enabled {
		return LocalReport{SchemaVersion: SchemaVersion}
	}
	o.reportMu.RLock()
	findings := make([]Finding, len(o.report))
	copy(findings, o.report)
	o.reportMu.RUnlock()

	return LocalReport{
		SchemaVersion:     SchemaVersion,
		GeneratedAt:       o.now().UTC(),
		Capacity:          o.reportCapacity,
		TotalFindings:     len(findings),
		DeduplicatedCount: o.deduplicated.Load(),
		DroppedCount:      o.dropped.Load(),
		EvictedCount:      o.evicted.Load(),
		Findings:          findings,
	}
}
