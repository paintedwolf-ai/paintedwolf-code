package observation

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestOverflowThenReadThenCheckFresh(t *testing.T) {
	t.Parallel()
	facts := VisibilityFacts{
		AdapterName:                        "fuse-linux",
		UntouchedVisibility:                VisibilityLive,
		SupportsInvalidation:               true,
		SupportsNegativeLookupInvalidation: true,
		SupportsDirCookieInvalidation:      true,
		AttributionCompleteness:            CompletenessComplete,
	}
	fx := newTestFixture(t, facts)
	qp := layeredfs.QualifiedPath{RootID: "root-a", Rel: "pkg/fresh.go"}
	writeTrunkInPlace(t, fx.trunkA, "pkg/fresh.go", []byte("package pkg\n"))

	// An overflow happens before any read or check.
	fx.tracker.RecordWatcherOverflow("root-a", "fsevents_overflow")

	// A read after the overflow must be recorded as fresh with complete attribution.
	_, err := fx.core.ReadFile(qp)
	testutil.FailErr(t, "ReadFile after overflow", err)

	latest, ok := fx.tracker.LatestObservationForPath(qp)
	if !ok {
		t.Fatal("expected post-overflow observation")
	}
	if latest.Uncertain || latest.Completeness != CompletenessComplete {
		t.Fatalf("post-overflow read must stay fresh and complete, got %+v", latest)
	}

	// A check bound after the overflow and read must evaluate as fresh.
	binding := fx.tracker.BindVerificationReceipt("rcpt-after-overflow", "ckpt-1", []string{"root-a"})
	eval := fx.tracker.EvaluateReceiptFreshness(binding, "ckpt-1")
	if eval.Stale || eval.UncertainOverflow {
		t.Fatalf("check after overflow and read must be fresh, got %+v", eval)
	}
}

func TestCheckThenOverflowStale(t *testing.T) {
	t.Parallel()
	facts := VisibilityFacts{
		AdapterName:                        "fuse-linux",
		UntouchedVisibility:                VisibilityLive,
		SupportsInvalidation:               true,
		SupportsNegativeLookupInvalidation: true,
		SupportsDirCookieInvalidation:      true,
		AttributionCompleteness:            CompletenessComplete,
	}
	fx := newTestFixture(t, facts)
	qp := layeredfs.QualifiedPath{RootID: "root-a", Rel: "pkg/checked.go"}
	writeTrunkInPlace(t, fx.trunkA, "pkg/checked.go", []byte("package pkg\n"))

	_, err := fx.core.ReadFile(qp)
	testutil.FailErr(t, "ReadFile before check", err)

	binding := fx.tracker.BindVerificationReceipt("rcpt-before-overflow", "ckpt-1", []string{"root-a"})
	fx.tracker.RecordWatcherOverflow("root-a", "fsevents_overflow")

	eval := fx.tracker.EvaluateReceiptFreshness(binding, "ckpt-1")
	if !eval.Stale || eval.StaleReason != StaleReasonWatcherOverflowUncertain || !eval.UncertainOverflow {
		t.Fatalf("check before overflow must become stale, got %+v", eval)
	}
}

func TestSingleOverflowEmitsOneNoticeSecondRequestNone(t *testing.T) {
	t.Parallel()
	facts := VisibilityFacts{
		AdapterName:                        "fuse-linux",
		UntouchedVisibility:                VisibilityLive,
		SupportsInvalidation:               true,
		SupportsNegativeLookupInvalidation: true,
		SupportsDirCookieInvalidation:      true,
		AttributionCompleteness:            CompletenessComplete,
	}
	fx := newTestFixture(t, facts)

	fx.tracker.RecordWatcherOverflow("root-a", "fsevents_overflow")

	first, ok := fx.tracker.ConsumeTrunkChangedNotice()
	if !ok || first == nil {
		t.Fatal("expected first ConsumeTrunkChangedNotice to report overflow")
	}
	if !first.UncertainOverflow || !slices.Contains(first.OverflowReasons, "fsevents_overflow") {
		t.Fatalf("expected overflow reason in first notice, got %+v", first)
	}

	second, stillPending := fx.tracker.ConsumeTrunkChangedNotice()
	if stillPending || second != nil {
		t.Fatalf("expected second ConsumeTrunkChangedNotice to return no notice, got ok=%v notice=%+v", stillPending, second)
	}
}
