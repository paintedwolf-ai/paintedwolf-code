package workerworkspace

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/observation"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func newOpeningTestService(t *testing.T) (*Service, string, []projectroot.RootRef, *observation.Tracker) {
	t.Helper()
	trunkDir := t.TempDir()
	testutil.FailErr(t, "write trunk file", os.WriteFile(filepath.Join(trunkDir, "main.go"), []byte("package main\n"), 0o600))

	svc := New(nil, nil, nil)
	t.Cleanup(svc.Close)
	svc.SetViewCapabilitiesResolver(func(_, _, _, _ string) (observation.ViewCapabilityDescriptor, bool) {
		return observation.ViewCapabilityDescriptor{
			ViewID: "view-opening-test",
			Facts: observation.VisibilityFacts{
				AdapterName:                        "fuse-linux",
				UntouchedVisibility:                observation.VisibilityLive,
				SupportsInvalidation:               true,
				SupportsNegativeLookupInvalidation: true,
				SupportsDirCookieInvalidation:      true,
				AttributionCompleteness:            observation.CompletenessComplete,
			},
		}, true
	})

	roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: trunkDir, IsPrimary: true}}
	tr := svc.EnsureTracker("job-opening", "sess-opening", trunkDir, "", roots)
	if tr == nil {
		t.Fatal("expected tracker")
	}
	return svc, trunkDir, roots, tr
}

func pureOpeningEvent(trunkDir string, incarnation uint64, epoch repochange.Epoch) repochange.Event {
	return repochange.Event{
		ProjectDir:         trunkDir,
		Kind:               repochange.WorktreeChanged,
		Source:             repochange.SourceWatcher,
		ProducerCause:      repochange.CauseOpeningBind,
		FirstWorktreeEpoch: epoch.Value,
		WorktreeEpoch:      epoch.Value,
		EpochBootID:        epoch.BootID,
		Opening: repochange.OpeningProvenance{
			Incarnation: incarnation,
			Epoch:       epoch,
		},
		Changes: []repochange.WorktreeChange{{
			Path:   ".",
			Kind:   repochange.WorktreeChangeResync,
			Source: repochange.SourceWatcher,
		}},
	}
}

func TestPureOpeningEpochBeforeReadDeliveredAfterReadStaysFresh(t *testing.T) {
	svc, trunkDir, roots, tr := newOpeningTestService(t)

	// Opening epoch is established before the read occurs.
	openingEpoch := repochange.CurrentEpoch(trunkDir)

	obs, ok := svc.ObserveReadWithFacts("job-opening", "sess-opening", trunkDir, "", roots, tools.WorkerFileObservationFacts{
		RootID:   "primary",
		RelPath:  "main.go",
		AbsPath:  filepath.Join(trunkDir, "main.go"),
		Layer:    string(layeredfs.LayerTrunk),
		SHA256:   "sha-main-v1",
		Size:     13,
		Complete: true,
	})
	if !ok || obs.Uncertain {
		t.Fatalf("expected fresh read observation, got ok=%v obs=%+v", ok, obs)
	}

	binding, ok := svc.BindVerificationReceipt("job-opening", "sess-opening", trunkDir, "", "chk-open-fresh", "ckpt-1", []string{"primary"})
	if !ok {
		t.Fatal("expected BindVerificationReceipt to succeed")
	}

	// Deliver the PureOpening event after the read and binding (simulating delayed 75ms delivery).
	ev := pureOpeningEvent(trunkDir, 1, openingEpoch)
	if _, pure := ev.PureOpening(); !pure {
		t.Fatalf("expected PureOpening event, got %+v", ev)
	}
	handleWorkspaceRepoChange(svc, t.Context(), ev)

	latest, found := tr.LatestObservationForPath(layeredfs.QualifiedPath{RootID: "primary", Rel: "main.go"})
	if !found || latest.Uncertain {
		t.Fatalf("read after opening epoch must remain fresh, got found=%v obs=%+v", found, latest)
	}
	eval := tr.EvaluateReceiptFreshness(binding, "ckpt-1")
	if eval.Stale || eval.UncertainOverflow {
		t.Fatalf("check bound after opening epoch must remain fresh, got %+v", eval)
	}
	if notice, pending := tr.ConsumeTrunkChangedNotice(); pending || notice != nil {
		t.Fatalf("pure opening before read must not emit trunk.changed notice, got %+v", notice)
	}
}

func TestWatcherOpenedAgainAfterReadMarksUncertain(t *testing.T) {
	svc, trunkDir, roots, tr := newOpeningTestService(t)

	readEpoch := repochange.CurrentEpoch(trunkDir)

	obs, ok := svc.ObserveReadWithFacts("job-opening", "sess-opening", trunkDir, "", roots, tools.WorkerFileObservationFacts{
		RootID:   "primary",
		RelPath:  "main.go",
		AbsPath:  filepath.Join(trunkDir, "main.go"),
		Layer:    string(layeredfs.LayerTrunk),
		SHA256:   "sha-main-v1",
		Size:     13,
		Complete: true,
	})
	if !ok || obs.Uncertain {
		t.Fatalf("expected fresh read observation before reopen, got ok=%v obs=%+v", ok, obs)
	}

	binding, ok := svc.BindVerificationReceipt("job-opening", "sess-opening", trunkDir, "", "chk-reopen-stale", "ckpt-1", []string{"primary"})
	if !ok {
		t.Fatal("expected BindVerificationReceipt to succeed")
	}

	// Watcher opens again after the read with a strictly newer opening epoch.
	reopenEpoch := repochange.Epoch{BootID: readEpoch.BootID, Value: readEpoch.Value + 1}
	ev := pureOpeningEvent(trunkDir, 2, reopenEpoch)
	if _, pure := ev.PureOpening(); !pure {
		t.Fatalf("expected PureOpening event, got %+v", ev)
	}
	handleWorkspaceRepoChange(svc, t.Context(), ev)

	latest, found := tr.LatestObservationForPath(layeredfs.QualifiedPath{RootID: "primary", Rel: "main.go"})
	if !found || !latest.Uncertain || latest.Provenance != observation.ProvenanceUncertainOverflow {
		t.Fatalf("read before watcher reopen must become uncertain, got found=%v obs=%+v", found, latest)
	}
	eval := tr.EvaluateReceiptFreshness(binding, "ckpt-1")
	if !eval.Stale || eval.StaleReason != observation.StaleReasonWatcherOverflowUncertain || !eval.UncertainOverflow {
		t.Fatalf("check bound before watcher reopen must become stale, got %+v", eval)
	}
}
