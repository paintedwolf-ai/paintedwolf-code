package verification

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries/deliverytest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type workerCheckReads struct {
	transcript.Transcript
	history []api.Message
	jobErr  error
	noChat  bool
}

func (r *workerCheckReads) Get(_ context.Context, id string) (*api.Session, error) {
	if id == "child" {
		child := &api.Session{ID: id, ParentSessionID: "intermediate", ProjectID: testdbseed.DefaultProjectID}
		if !r.noChat {
			child.RootSessionID = "parent"
		}
		return child, nil
	}
	return nil, errors.New("parent unavailable")
}

func (r *workerCheckReads) GetWorkerJobMessages(context.Context, string, string) ([]api.Message, error) {
	return r.history, r.jobErr
}

func (r *workerCheckReads) GetMessages(context.Context, string) ([]api.Message, error) {
	return r.history, nil
}

func TestSettledChecksRequireReadableRecordsAndComparableChecks(t *testing.T) {
	task := &api.WorkerTask{ID: "job", ChildSessionID: "child"}
	invocation := &api.InvocationReceipt{
		ID: "check", Tool: "command", ToolCallID: "call", Status: api.InvocationStatusCompleted,
		SourceRevision: "revision", SourceRootDigest: "digest", SourceVerdict: api.SourceVerdictFailed,
	}
	result := &api.ToolResult{Invocation: invocation}
	reads := &workerCheckReads{history: []api.Message{{Role: api.MessageRoleTool, ToolResult: result}}}
	m := New(reads, reads, nil, transcript.New(nil, reads, nil, nil, nil))
	m.SetDeliveries(deliverytest.Of())
	m.SetDataDir(t.TempDir())
	ledger := inspector.NewJSONLStore(inspector.DefaultEvidenceDir)
	m.SetEvidenceStore(ledger)
	surveys := 0
	m.SetRevisionSource(func(context.Context, string) (string, string) {
		surveys++
		return "revision", "digest"
	})
	unavailable := func(step string, wantErr bool) {
		t.Helper()
		source, ids, err := m.SettledWorkerChecks(t.Context(), task)
		if (err != nil) != wantErr {
			t.Fatalf("%s: read error = %v, want error %t", step, err, wantErr)
		}
		if surveys != 0 || len(ids) != 0 || source.Revision != "" || source.RootDigest != "" {
			t.Fatalf("%s surveyed %d times, returned %+v and %v", step, surveys, source, ids)
		}
	}
	unavailable("ordinary command", false)
	result.ToolArgs = map[string]any{"command": "true | verify"}
	reads.jobErr = errors.New("job transcript offline")
	unavailable("transcript error", true)
	reads.jobErr = nil
	reads.noChat = true
	if _, err := m.WorkerSourceRuns(t.Context(), task.ChildSessionID); !errors.Is(err, errChatUnknown) {
		t.Fatalf("missing chat lost: %v", err)
	}
	unavailable("missing chat", true)
	child, err := reads.Get(t.Context(), task.ChildSessionID)
	testutil.FailErr(t, "load child", err)
	m.RecordSourceRunEvidence(t.Context(), child.ID, child, ProducerVerify, tools.SourceRunCapture{
		CheckID: "misplaced", Command: "check", IsCheck: true, Verdict: api.SourceVerdictFailed,
	})
	for _, id := range []string{child.ID, child.ParentSessionID, "parent"} {
		records, err := ledger.ReadAll(t.Context(), m.EvidenceRootFor(child), id, VerifySlot, evidence.GateTypeVerify)
		testutil.FailErr(t, "read unverified chat", err)
		if len(records) != 0 {
			t.Fatalf("stored a terminal check under %q without a known chat", id)
		}
	}
	reads.noChat = false
	invocation.SourceRevision = ""
	unavailable("missing revision", false)
	invocation.SourceRevision = "revision"
	source, ids, err := m.SettledWorkerChecks(t.Context(), task)
	testutil.FailErr(t, "settle failed check", err)
	if surveys != 1 || len(ids) != 1 || ids[0] != invocation.ID || source.Revision != "revision" || source.RootDigest != "digest" {
		t.Fatalf("failed check surveyed %d times, returned %+v and %v", surveys, source, ids)
	}
	testutil.FailErr(t, "record malformed job association", ledger.Append(t.Context(), m.EvidenceRootFor(child), evidence.Record{
		RunID: "parent", GateType: string(evidence.GateTypeVerify), Slot: VerifySlot, GateVerdict: api.SourceVerdictPassed,
		Artifacts: map[string]any{
			"producer": ProducerVerify, "session_id": child.ID, "check_id": "call", "worker_job_id": 42,
			"source_revision": "revision", "source_root_digest": "digest",
		},
	}))
	surveys = 0
	unavailable("invalid job must not fall back to a matching launch", true)
}

func TestWorkerChecksFollowTheJobAcrossSessionReuse(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	reads := &workerCheckReads{}
	m := New(reads, reads, nil, transcript.New(nil, reads, nil, nil, nil))
	m.SetDeliveries(deliverytest.Of())
	m.SetDataDir(t.TempDir())
	m.SetEvidenceStore(inspector.NewJSONLStore(inspector.DefaultEvidenceDir))
	child, err := reads.Get(ctx, "child")
	testutil.FailErr(t, "load worker", err)
	task := &api.WorkerTask{ID: "current", ChildSessionID: child.ID}
	record := func(job, id string) {
		m.RecordSourceRunEvidence(workercontext.WithJob(ctx, job), child.ID, child, ProducerCommand, tools.SourceRunCapture{
			CheckID: id, Command: "make check", Cwd: ".", IsCheck: true, Verdict: api.SourceVerdictPassed,
			SourceRevision: "revision", SourceRootDigest: "digest",
		})
	}
	record("earlier", "first")
	record(task.ID, "second")
	proof, err := m.WorkerJobChecks(ctx, task)
	testutil.FailErr(t, "read checks for current job", err)
	if len(proof.InvocationReceipts) != 1 {
		t.Fatalf("current job receipts = %+v", proof.InvocationReceipts)
	}
	got := proof.InvocationReceipts[0]
	if got.WorkerJobID != task.ID || got.CheckID != "second" || got.Verdict != api.SourceVerdictPassed ||
		got.Command != "make check" || got.Cwd != "." || got.SourceRevision != "revision" || got.SourceRootDigest != "digest" {
		t.Fatalf("current check = %+v", got)
	}
	// A matching launch cannot transfer a different job's result.
	reads.history = []api.Message{{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{ToolCallID: "first"}}}
	proof, err = m.WorkerJobChecks(ctx, task)
	testutil.FailErr(t, "read conflicting launch", err)
	if ids, comparable := proof.CheckIDs(); comparable || len(ids) != 0 {
		t.Fatalf("conflicting launch supplied checks %v", ids)
	}
}

type phaseVerification struct {
	required bool
	err      error
}

func (p phaseVerification) ActivePhaseRequiresEvidence(context.Context, string, string) (bool, error) {
	return p.required, p.err
}

func TestUnreadableVerificationCannotOpenTheGateOrStartRepair(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	reads := &workerCheckReads{}
	m := New(reads, reads, nil, transcript.New(nil, reads, nil, nil, nil))
	m.SetDeliveries(deliverytest.Of())
	m.SetDataDir(t.TempDir())
	m.SetEvidenceStore(inspector.NewJSONLStore(inspector.DefaultEvidenceDir))
	child, err := reads.Get(ctx, "child")
	testutil.FailErr(t, "load worker", err)
	m.SetRevisionSource(func(context.Context, string) (string, string) { return "revision", "digest" })
	m.RecordSourceRunEvidence(workercontext.WithJob(ctx, "job"), child.ID, child, ProducerVerify, tools.SourceRunCapture{
		CheckID: "check", Command: "make check", Cwd: ".", IsCheck: true, Verdict: api.SourceVerdictPassed,
		SourceRevision: "revision", SourceRootDigest: "digest",
	})
	check := func(step string, wantRequired, wantPassed bool) {
		t.Helper()
		required, passed, repair, unverified := m.WorkflowGateState(ctx, child, nil)
		if required != wantRequired || passed != wantPassed || repair || unverified {
			t.Fatalf("%s: required=%t passed=%t repair=%t unverified=%t", step, required, passed, repair, unverified)
		}
	}
	m.SetWorkflow(phaseVerification{})
	check("no verification required", false, false)
	m.SetWorkflow(phaseVerification{err: errors.New("phase unavailable")})
	check("unreadable phase", true, false)
	m.SetWorkflow(phaseVerification{required: true})
	check("readable evidence", true, true)

	path := filepath.Join(m.EvidenceRootFor(child), inspector.EvidencePath(inspector.DefaultEvidenceDir, child.RootSessionID, VerifySlot, evidence.GateTypeVerify))
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	testutil.FailErr(t, "open evidence", err)
	_, err = f.WriteString("{")
	testutil.FailErr(t, "interrupt next record", errors.Join(err, f.Close()))
	check("incomplete evidence after a passing check", true, false)
	if _, _, _, err := m.GateState(ctx, child, nil); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("gate read lost incomplete record: %v", err)
	}
	if runs, err := m.WorkerSourceRuns(ctx, child.ID); !errors.Is(err, io.ErrUnexpectedEOF) || len(runs) != 0 {
		t.Fatalf("worker returned partial evidence: %+v, %v", runs, err)
	}
}

func TestUnidentifiedSourceAndUnreadableRootKeepGateClosed(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	reads := &workerCheckReads{}
	m := New(reads, reads, nil, transcript.New(nil, reads, nil, nil, nil))
	m.SetDeliveries(deliverytest.Of())
	m.SetDataDir(t.TempDir())
	m.SetEvidenceStore(inspector.NewJSONLStore(inspector.DefaultEvidenceDir))
	m.SetWorkflow(phaseVerification{required: true})
	child, err := reads.Get(ctx, "child")
	testutil.FailErr(t, "load worker", err)

	m.SetRevisionSource(func(context.Context, string) (string, string) { return "revision", "digest" })
	m.RecordSourceRunEvidence(workercontext.WithJob(ctx, "job-1"), child.ID, child, ProducerVerify, tools.SourceRunCapture{
		CheckID: "check-1", Command: "make check", Cwd: ".", IsCheck: true, Verdict: api.SourceVerdictPassed,
		SourceRevision: "revision", SourceRootDigest: "digest",
	})

	// Unidentified source with a check on record must return an error and keep all gate flags false.
	m.SetRevisionSource(func(context.Context, string) (string, string) { return "", "" })
	passed, repair, unverified, err := m.GateState(ctx, child, nil)
	if !errors.Is(err, errSourceUnidentified) {
		t.Fatalf("unidentified source error = %v, want %v", err, errSourceUnidentified)
	}
	if passed || repair || unverified {
		t.Fatalf("unidentified source leaked gate flags: passed=%t repair=%t unverified=%t", passed, repair, unverified)
	}
	required, wfPassed, wfRepair, wfUnverified := m.WorkflowGateState(ctx, child, nil)
	if !required || wfPassed || wfRepair || wfUnverified {
		t.Fatalf("unidentified source WorkflowGateState = required=%t passed=%t repair=%t unverified=%t", required, wfPassed, wfRepair, wfUnverified)
	}
	eval, evalErr := m.EvaluateSourceGate(ctx, child, nil)
	if !errors.Is(evalErr, errSourceUnidentified) || !eval.Required || eval.Passed || eval.Repair || eval.Exhausted {
		t.Fatalf("unidentified source EvaluateSourceGate = %+v, %v", eval, evalErr)
	}

	// A missing chat must not fall back to the worker or its immediate parent.
	m.SetRevisionSource(func(context.Context, string) (string, string) { return "revision", "digest" })
	child.RootSessionID = ""
	passed, repair, unverified, err = m.GateState(ctx, child, nil)
	if !errors.Is(err, errChatUnknown) {
		t.Fatalf("missing chat error = %v, want %v", err, errChatUnknown)
	}
	if passed || repair || unverified {
		t.Fatalf("missing chat leaked gate flags: passed=%t repair=%t unverified=%t", passed, repair, unverified)
	}
	required, wfPassed, wfRepair, wfUnverified = m.WorkflowGateState(ctx, child, nil)
	if !required || wfPassed || wfRepair || wfUnverified {
		t.Fatalf("missing chat WorkflowGateState = required=%t passed=%t repair=%t unverified=%t", required, wfPassed, wfRepair, wfUnverified)
	}
	eval, evalErr = m.EvaluateSourceGate(ctx, child, nil)
	if !errors.Is(evalErr, errChatUnknown) || !eval.Required || eval.Passed || eval.Repair || eval.Exhausted {
		t.Fatalf("missing chat EvaluateSourceGate = %+v, %v", eval, evalErr)
	}
	child.RootSessionID = "parent"

	// Control: genuinely exhausted attempts against an identified source still set unverified=true with nil error.
	exhaustedReads := &workerCheckReads{}
	exhaustedSvc := New(exhaustedReads, exhaustedReads, nil, transcript.New(nil, exhaustedReads, nil, nil, nil))
	exhaustedSvc.SetDataDir(t.TempDir())
	exhaustedSvc.SetEvidenceStore(inspector.NewJSONLStore(inspector.DefaultEvidenceDir))
	exhaustedSvc.SetWorkflow(phaseVerification{required: true})
	exhaustedSvc.SetRevisionSource(func(context.Context, string) (string, string) { return "revision", "digest" })
	for i := range MaxAttemptsPerRun {
		exhaustedSvc.RecordSourceRunEvidence(workercontext.WithJob(ctx, "job-fail"), child.ID, child, ProducerVerify, tools.SourceRunCapture{
			CheckID: "fail-" + string(rune('a'+i)), Command: "make check", Cwd: ".", IsCheck: true, Verdict: api.SourceVerdictFailed,
			SourceRevision: "revision", SourceRootDigest: "digest",
		})
	}
	passed, repair, unverified, err = exhaustedSvc.GateState(ctx, child, nil)
	if err != nil || passed || repair || !unverified {
		t.Fatalf("exhausted control GateState = passed=%t repair=%t unverified=%t err=%v", passed, repair, unverified, err)
	}
}
