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

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	stop := ledger.Snapshots.ObserveSurveys(func(sourcesnapshot.SurveyEvent) {
		once.Do(func() { close(entered) })
		<-release
	})
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		sourceledger.VerificationState(ctx, ledger.Inventory, sess.WorkspacePath)
	}()
	defer func() { close(release); <-done }()
	select {
	case <-entered:
	case <-done:
		t.Fatal("source capture returned before its survey")
	}

	var reads atomic.Int64
	v.SetRevisionSource(func(context.Context, string) (string, string) {
		reads.Add(1)
		return "revision", "root"
	})
	assemble := func() string {
		return s.SynthesisEvidenceForAssembly(ctx, sess, "", surface.ImplementSessionState{})
	}
	if got := assemble(); got != "" || reads.Load() != 0 {
		t.Fatalf("empty history emitted evidence=%v or read source %d times", got != "", reads.Load())
	}
	rec := evidence.Record{
		GateType: string(evidence.GateTypeVerify), Slot: verification.VerifySlot, RunID: sess.ID,
		GateVerdict: string(evidence.GateVerdictPassed), RecordedAt: time.Unix(1700000000, 0).UTC().Format(time.RFC3339Nano),
		Artifacts: map[string]any{"check_id": "verified", "is_check": true, "producer": verification.ProducerVerify,
			"command": "test runner", "cwd": ".", "source_revision": "revision", "source_root_digest": "root"},
	}
	testutil.FailErr(t, "persist passing receipt", records.Append(ctx, v.EvidenceRootFor(sess), rec))
	var out executionObservations
	testutil.FailErr(t, "decode observations", json.Unmarshal([]byte(assemble()), &out))
	if out.SourceChecks == nil || len(out.SourceChecks.Checks) != 1 {
		t.Fatal("assembly omitted the recorded check")
	}
	check := out.SourceChecks.Checks[0]
	if reads.Load() != 0 || check.Match != verification.SourceUnknown || check.Verdict != rec.GateVerdict {
		t.Fatalf("unexpected history projection: reads=%d match=%s verdict=%s", reads.Load(), check.Match, check.Verdict)
	}
	passed, repair, unverified := v.GateState(ctx, sess, nil)
	if !passed || repair || unverified || reads.Load() != 1 {
		t.Fatal("authoritative gate did not independently verify the receipt")
	}
}
