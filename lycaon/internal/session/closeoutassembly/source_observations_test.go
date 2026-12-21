package closeoutassembly

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type assemblySession struct{ session *api.Session }

func (s assemblySession) Get(context.Context, string) (*api.Session, error) {
	return s.session, nil
}

func TestAssemblyKeepsHistoricalChecksIndependentOfSourceCapture(t *testing.T) {
	ctx := t.Context()
	sess := &api.Session{ID: "parent", ProjectID: "project", WorkspacePath: t.TempDir()}
	store := assemblySession{sess}
	t.Cleanup(func() { repochange.CloseRoot(sess.WorkspacePath) })
	ledger := sourceledger.New(testdbfixture.Open(t, "store.db"), t.TempDir(), sourceledger.Timing{})
	t.Cleanup(func() { _ = ledger.Snapshots.Close() })
	v := verification.New(store, closeoutSession{}, scope.New(nil), nil)
	v.SetDataDir(t.TempDir())
	records := inspector.NewJSONLStore(inspector.DefaultEvidenceDir)
	v.SetEvidenceStore(records)
	v.SetSourceObservations(ledger.Inventory)
	s := New(store, closeoutSession{}, closeoutSession{}, nil, nil)
	s.SetSourceVerification(v)

	release := holdSourceSurvey(t, ledger, sess.WorkspacePath)
	defer release()

	var reads atomic.Int64
	countRead := func(context.Context, string) (string, string) {
		reads.Add(1)
		return "revision", "root"
	}
	v.SetRevisionSource(countRead)
	assemble := func() (string, *modelcall.CloseoutObservations) {
		return s.SynthesisEvidenceForAssembly(ctx, sess, "", surface.ImplementSessionState{})
	}
	if got, obs := assemble(); got != "" || obs != nil || reads.Load() != 0 {
		t.Fatalf("empty history emitted evidence=%v obs=%v or read source %d times", got != "", obs != nil, reads.Load())
	}
	v.SetRevisionSource(nil)
	if got, obs := assembleWhileSurveyHeld(t, s, sess); got != "" || obs != nil {
		t.Fatal("empty history emitted evidence while the survey was held")
	}
	rec := evidence.Record{
		GateType: string(evidence.GateTypeVerify), Slot: verification.VerifySlot, RunID: sess.ID,
		GateVerdict: string(evidence.GateVerdictPassed), RecordedAt: time.Unix(1700000000, 0).UTC().Format(time.RFC3339Nano),
		Artifacts: map[string]any{"check_id": "verified", "is_check": true, "producer": verification.ProducerVerify,
			"command": "test runner", "cwd": ".", "source_revision": "revision", "source_root_digest": "root"},
	}
	testutil.FailErr(t, "persist passing receipt", records.Append(ctx, v.EvidenceRootFor(sess), rec))
	v.SetRevisionSource(countRead)
	rawBlock, obs := assemble()
	var out modelcall.CloseoutObservations
	testutil.FailErr(t, "decode observations", json.Unmarshal([]byte(rawBlock), &out))
	if obs == nil || obs.VerificationSummary == nil || len(obs.VerificationSummary.Attempts) != 1 {
		t.Fatal("assembly omitted typed closeout observations")
	}
	if out.VerificationSummary == nil || len(out.VerificationSummary.Attempts) != 1 {
		t.Fatal("assembly omitted the recorded check")
	}
	check := obs.VerificationSummary.Attempts[0]
	if reads.Load() != 0 || check.SourceMatch != string(verification.SourceUnknown) || check.ObservedVerdict != api.VerificationObservedVerdictPassed {
		t.Fatalf("unexpected history projection: reads=%d match=%s verdict=%s", reads.Load(), check.SourceMatch, check.ObservedVerdict)
	}
	if out.VerificationSummary.Attempts[0].CheckRef != check.CheckRef || out.VerificationSummary.Attempts[0].SourceMatch != check.SourceMatch {
		t.Fatalf("typed observations diverged from rendered snapshot: typed=%+v rendered=%+v", check, out.VerificationSummary.Attempts[0])
	}
	v.SetRevisionSource(nil)
	got, heldObs := assembleWhileSurveyHeld(t, s, sess)
	var projected modelcall.CloseoutObservations
	testutil.FailErr(t, "decode held-survey projection", json.Unmarshal([]byte(got), &projected))
	if heldObs == nil || heldObs.VerificationSummary == nil || len(heldObs.VerificationSummary.Attempts) != 1 ||
		heldObs.VerificationSummary.Attempts[0].SourceMatch != string(verification.SourceUnknown) || heldObs.VerificationSummary.Attempts[0].ObservedVerdict != api.VerificationObservedVerdictPassed {
		t.Fatal("held survey changed typed historical evidence")
	}
	if projected.VerificationSummary == nil || len(projected.VerificationSummary.Attempts) != 1 ||
		projected.VerificationSummary.Attempts[0].SourceMatch != string(verification.SourceUnknown) || projected.VerificationSummary.Attempts[0].ObservedVerdict != api.VerificationObservedVerdictPassed {
		t.Fatal("held survey changed historical evidence")
	}

	v.SetRevisionSource(func(context.Context, string) (string, string) {
		if reads.Add(1) == 1 {
			return "revision", "root"
		}
		return "changed", "root"
	})
	passed, repair, unverified := v.GateState(ctx, sess, nil)
	if !passed || repair || unverified || reads.Load() != 1 {
		t.Fatal("authoritative gate did not independently verify the receipt")
	}
	passed, repair, unverified = v.GateState(ctx, sess, nil)
	if passed || !repair || unverified || reads.Load() != 2 {
		t.Fatal("authoritative gate accepted a stale receipt")
	}
}

func assembleWhileSurveyHeld(t *testing.T, s *Service, sess *api.Session) (string, *modelcall.CloseoutObservations) {
	t.Helper()
	guard, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	got, obs := s.SynthesisEvidenceForAssembly(guard, sess, "", surface.ImplementSessionState{})
	testutil.FailErr(t, "assembly watchdog", guard.Err())
	return got, obs
}

func holdSourceSurvey(t *testing.T, ledger *sourceledger.Store, root string) func() {
	t.Helper()
	ctx := t.Context()
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	stop := ledger.Snapshots.ObserveSurveys(func(sourcesnapshot.SurveyEvent) {
		once.Do(func() { close(entered) })
		<-release
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		sourceledger.VerificationState(ctx, ledger.Inventory, root)
	}()
	finish := sync.OnceFunc(func() { close(release); <-done; stop() })
	t.Cleanup(finish)
	select {
	case <-entered:
		return finish
	case <-done:
		t.Fatal("source capture returned before its survey")
		return finish
	}
}
