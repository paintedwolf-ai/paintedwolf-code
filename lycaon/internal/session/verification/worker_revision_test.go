package verification

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/testdbseed"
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
	m.SetEvidenceStore(inspector.NewJSONLStore(inspector.DefaultEvidenceDir))
	surveys := 0
	m.SetRevisionSource(func(context.Context, string) (string, string) {
		surveys++
		return "revision", "digest"
	})
	unavailable := func(step string) {
		t.Helper()
		source, ids := m.SettledWorkerChecks(t.Context(), task)
		if surveys != 0 || len(ids) != 0 || source.Revision != "" || source.RootDigest != "" {
			t.Fatalf("%s surveyed %d times, returned %+v and %v", step, surveys, source, ids)
		}
	}
	unavailable("ordinary command")
	result.ToolArgs = map[string]any{"verification": true}
	reads.jobErr = errors.New("job transcript offline")
	unavailable("transcript error")
	reads.jobErr = nil
	reads.parentErr = errors.New("unavailable parent")
	if _, err := m.WorkerSourceRuns(t.Context(), task.ChildSessionID); !errors.Is(err, reads.parentErr) {
		t.Fatalf("ancestry error lost: %v", err)
	}
	unavailable("ancestry error")
	reads.parentErr = nil
	invocation.SourceRevision = ""
	unavailable("missing revision")
	invocation.SourceRevision = "revision"
	source, ids := m.SettledWorkerChecks(t.Context(), task)
	if surveys != 1 || len(ids) != 1 || ids[0] != invocation.ID || source.Revision != "revision" || source.RootDigest != "digest" {
		t.Fatalf("failed check surveyed %d times, returned %+v and %v", surveys, source, ids)
	}
}
