package verification

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/observation"
	"github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func checkRecord(id, revision, root string, at time.Time) evidence.Record {
	return evidence.Record{GateType: string(evidence.GateTypeVerify), Slot: VerifySlot,
		GateVerdict: string(evidence.GateVerdictPassed), RecordedAt: at.Format(time.RFC3339Nano),
		Artifacts: map[string]any{"check_id": id, "is_check": true, "producer": ProducerVerify,
			"command": "test runner", "cwd": ".", "source_revision": revision, "source_root_digest": root}}
}

func TestSourceObservationsIntentBoundaryUsesUserTimestamp(t *testing.T) {
	when := time.Now().UTC()
	history := []api.Message{{Role: api.MessageRoleUser, CreatedAt: when}}
	for _, next := range []api.Message{
		{Role: api.MessageRoleTool, CreatedAt: when.Add(time.Second)},
		{Role: api.MessageRoleUser, Visibility: api.MessageVisibilityInternal, CreatedAt: when.Add(2 * time.Second)},
		{Role: api.MessageRoleUser, Kind: api.MessageKindUserContinuation, CreatedAt: when.Add(3 * time.Second)},
	} {
		if got := boundaryTime(history); !got.Equal(when) {
			t.Fatalf("intent boundary=%v, want %v", got, when)
		}
		history = append(history, next)
	}
	if got := boundaryTime(history); !got.Equal(when) {
		t.Fatalf("host continuation moved intent boundary: %v", got)
	}
	if got := boundaryTime(nil); !got.IsZero() {
		t.Fatalf("absent intent acquired timestamp: %v", got)
	}
}

func TestObservedDependencyAndIncompleteAttributionInvalidateVerificationChecks(t *testing.T) {
	ctx := t.Context()
	sessions := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	sess.ProjectID, sess.WorkspacePath = "project", t.TempDir()

	m := New(sessions.Sessions, sessions.Transcript, scope.New(sessions.Sessions), nil)
	m.SetDataDir(t.TempDir())
	m.SetEvidenceStore(inspector.NewJSONLStore(inspector.DefaultEvidenceDir))
	m.SetRevisionSource(func(context.Context, string) (string, string) {
		return "rev-1", "root-1"
	})

	facts := observation.VisibilityFacts{AdapterName: "fuse-linux", UntouchedVisibility: observation.VisibilityLive, SupportsInvalidation: true, SupportsNegativeLookupInvalidation: true, SupportsDirCookieInvalidation: true, AttributionCompleteness: observation.CompletenessComplete}
	tracker, err := observation.NewTracker(observation.TrackerConfig{ViewID: "view-verify", Facts: facts})
	testutil.FailErr(t, "NewTracker", err)
	m.SetWorkspaceTrackers(oneTracker{tracker: tracker})

	depPath := layeredfs.QualifiedPath{RootID: "other-root", Rel: "shared/schema.json"}
	tracker.RecordServerFSObservation(layeredfs.ObservationEvent{
		Path:   depPath,
		Layer:  layeredfs.LayerTrunk,
		Kind:   layeredfs.ObserveRead,
		Size:   16,
		SHA256: "sha-schema-v1",
	})

	when := time.Now().UTC()
	rec := checkRecord("chk-cross-root", "rev-1", "root-1", when)
	rec.RunID = sess.ID
	testutil.FailErr(t, "append check", m.evidenceStore.Append(ctx, m.EvidenceRootFor(sess), rec))
	m.RegisterCheckBinding("chk-cross-root", tracker.BindVerificationReceipt("chk-cross-root", "ckpt-1", []string{"primary", "other-root"}))

	history := []api.Message{{Role: api.MessageRoleUser, Content: "Verify", CreatedAt: when.Add(-time.Second)}}

	// Unrelated trunk change outside observed set with complete attribution keeps check current.
	tracker.RecordTrunkChange(observation.TrunkChangeEvent{
		Path:      layeredfs.QualifiedPath{RootID: "primary", Rel: "docs/readme.md"},
		Kind:      observation.TrunkWriteInPlace,
		NewSHA256: "sha-readme-v2",
		NewSize:   20,
	})
	if !m.CheckMatchesCurrentSource(ctx, sess, "chk-cross-root", "rev-1", "root-1") {
		t.Fatal("expected unrelated change outside complete observed set to keep CheckMatchesCurrentSource true")
	}
	sum1 := m.VerificationSummary(ctx, sess, history)
	if sum1 == nil || len(sum1.Attempts) != 1 || sum1.Attempts[0].SourceMatch != api.VerificationSourceMatchCurrent {
		t.Fatalf("expected unrelated change outside complete observed set to keep VerificationSourceMatchCurrent, got %+v", sum1)
	}
	passed, _, _ := m.GateState(ctx, sess, history)
	if !passed {
		t.Fatal("expected GateState to pass before observed dependency change")
	}

	// Cross-root observed dependency change marks check stale and fails GateState.
	tracker.RecordTrunkChange(observation.TrunkChangeEvent{
		Path:      depPath,
		Kind:      observation.TrunkAtomicReplace,
		NewSHA256: "sha-schema-v2",
		NewSize:   18,
	})
	if m.CheckMatchesCurrentSource(ctx, sess, "chk-cross-root", "rev-1", "root-1") {
		t.Fatal("expected cross-root dependency change to invalidate CheckMatchesCurrentSource")
	}
	res, _, ok := m.EvaluateCheckFreshness(ctx, sess, "chk-cross-root")
	if !ok || !res.Stale || res.StaleReason != observation.StaleReasonObservedDependencyChanged {
		t.Fatalf("expected StaleReasonObservedDependencyChanged, got ok=%v res=%+v", ok, res)
	}
	sum2 := m.VerificationSummary(ctx, sess, history)
	if sum2 == nil || len(sum2.Attempts) != 1 || sum2.Attempts[0].SourceMatch != api.VerificationSourceMatchDifferentSource {
		t.Fatalf("expected cross-root dependency change to mark VerificationSourceMatchDifferentSource, got %+v", sum2)
	}
	display := m.AssemblyVerificationSummary(ctx, sess, history)
	if display == nil || len(display.Attempts) != 1 || display.Attempts[0].SourceMatch != api.VerificationSourceMatchDifferentSource ||
		display.Attempts[0].StaleReason != sum2.Attempts[0].StaleReason || display.Attempts[0].ObservedVerdict != sum2.Attempts[0].ObservedVerdict {
		t.Fatal("assembly lost the observed invalidation or its provenance")
	}
	passedAfter, repairAfter, _ := m.GateState(ctx, sess, history)
	if passedAfter || !repairAfter {
		t.Fatalf("expected stale observed check to fail GateState (passed=%v repair=%v)", passedAfter, repairAfter)
	}
}

// oneTracker serves a single observation tracker for every session.
type oneTracker struct{ tracker *observation.Tracker }

func (o oneTracker) TrackerForSession(string, string, string, string) (*observation.Tracker, string) {
	return o.tracker, "ckpt-1"
}

func (oneTracker) BindingForCheck(string, string, string, string) (observation.VerificationBinding, bool) {
	return observation.VerificationBinding{}, false
}

func (o oneTracker) BindVerificationReceipt(_, _, _, _, checkID, checkpointID string, scopeRoots []string) (observation.VerificationBinding, bool) {
	return o.tracker.BindVerificationReceipt(checkID, checkpointID, scopeRoots), true
}

type evidenceJobs struct{}

func (evidenceJobs) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	switch id {
	case "unreadable":
		return nil, false, errors.New("job read failed")
	case "assigned":
		return &api.WorkerTask{ID: id, WorkspaceRoot: "branch"}, true, nil
	}
	return nil, false, nil
}

func (j evidenceJobs) Get(id string) (*api.WorkerTask, bool) {
	task, ok, _ := j.ReadTask(context.Background(), id)
	return task, ok
}

func TestWorkerVerificationDoesNotSubstituteTheParentAfterAReadFailure(t *testing.T) {
	sess := &api.Session{ID: "child", ParentSessionID: "parent", AgentType: "implementer", WorkspacePath: "parent-root"}
	m := New(nil, nil, nil, nil)
	m.SetWorkers(evidenceJobs{})
	var roots []string
	m.SetRevisionSource(func(_ context.Context, root string) (string, string) {
		roots = append(roots, root)
		return "revision", root
	})
	matches := func(job, root string) bool {
		return m.CheckMatchesCurrentSource(workercontext.WithJob(t.Context(), job), sess, "check", "revision", root)
	}
	if matches("unreadable", sess.WorkspacePath) || len(roots) != 0 {
		t.Fatalf("read source roots %v without establishing the worker binding", roots)
	}
	if !matches("absent", sess.WorkspacePath) || !matches("assigned", "branch") {
		t.Fatalf("verification did not use the established root: %v", roots)
	}
}
