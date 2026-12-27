package verification

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type workerCheckReads struct {
	transcript.Transcript
	history   []api.Message
	jobErr    error
	parentErr error
}

func (r *workerCheckReads) Get(_ context.Context, id string) (*api.Session, error) {
	if id == "child" {
		return &api.Session{ID: id, ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID}, nil
	}
	return &api.Session{ID: id}, r.parentErr
}

func (r *workerCheckReads) GetWorkerJobMessages(context.Context, string, string) ([]api.Message, error) {
	return r.history, r.jobErr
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
	result.ToolArgs = map[string]any{"verification": true}
	reads.jobErr = errors.New("job transcript offline")
	unavailable("transcript error", true)
	reads.jobErr = nil
	reads.parentErr = errors.New("unavailable parent")
	if _, err := m.WorkerSourceRuns(t.Context(), task.ChildSessionID); !errors.Is(err, reads.parentErr) {
		t.Fatalf("ancestry error lost: %v", err)
	}
	unavailable("ancestry error", true)
	child, err := reads.Get(t.Context(), task.ChildSessionID)
	testutil.FailErr(t, "load child", err)
	m.RecordSourceRunEvidence(t.Context(), child.ID, child, ProducerVerify, tools.SourceRunCapture{
		CheckID: "misplaced", Command: "check", IsCheck: true, Verdict: api.SourceVerdictFailed,
	})
	records, err := ledger.ReadAll(t.Context(), m.EvidenceRootFor(child), child.ParentSessionID, VerifySlot, evidence.GateTypeVerify)
	testutil.FailErr(t, "read unresolved ancestor", err)
	if len(records) != 0 {
		t.Fatal("stored a terminal check under an unverified ancestor")
	}
	reads.parentErr = nil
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
