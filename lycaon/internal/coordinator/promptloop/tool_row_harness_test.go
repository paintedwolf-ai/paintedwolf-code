package promptloop

import (
	"context"
	"database/sql"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/zstdcodec"
	"github.com/lycaon/lycaon/pkg/api"
)

const rowSpillBytes = 64 << 10

// rowLedger keeps the receipts a commit recorded.
type rowLedger struct {
	invocation.Recorder
	recorded []api.InvocationReceipt
}

func (r *rowLedger) Record(_ context.Context, _ *sql.Tx, receipt api.InvocationReceipt) error {
	r.recorded = append(r.recorded, receipt)
	return nil
}

// rowHarness commits results through the pipeline a turn uses and keeps what
// every reader of them was given.
type rowHarness struct {
	loop     *PromptLoop
	sess     *api.Session
	hostDir  string
	ledger   *rowLedger
	st       *promptLoopTurnState
	last     time.Time
	observed []string
	rows     []api.Message
	// sourceRuns counts the verification runs put on record.
	sourceRuns int
	// files gives each retained result a session file; published lists them.
	files     bool
	published []outputviews.View
}

// Publish answers for the session's output folder.
func (h *rowHarness) Publish(_ context.Context, req outputviews.PublishRequest) (outputviews.View, error) {
	if !h.files {
		return outputviews.View{}, outputviews.ErrOutputViewUnavailable
	}
	name := "body.txt"
	if req.Representation == outputviews.RepresentationJSON && req.Complete {
		name = "body.json"
	}
	view := outputviews.View{
		OutputPath: "@output/results/result-1/" + name, BlobRelPath: req.BlobRelPath,
		Representation: req.Representation, Complete: req.Complete, RetainedBytes: req.RetainedBytes, OriginalBytes: req.OriginalBytes,
	}
	h.published = append(h.published, view)
	return view, nil
}

func newRowHarness(t *testing.T, maxBytes int, adjust ...func(*PromptLoopDeps)) *rowHarness {
	t.Helper()
	dataDir := t.TempDir()
	h := &rowHarness{
		sess:   &api.Session{ID: "row-session", ProjectID: "row-project"},
		ledger: &rowLedger{},
		st:     &promptLoopTurnState{},
	}
	h.hostDir = project.HostDataDir(dataDir, h.sess.ProjectID)
	h.st.coordinatorFrame.RunContext = api.CoordinatorRunContext{RunID: "row-run", CurrentPhase: "claims"}
	deps := PromptLoopDeps{
		Context: ContextDeps{Limits: func(context.Context, *api.Session) settings.SessionLimits {
			return settings.SessionLimits{MaxToolResultBytes: maxBytes, MaxToolSpillBytes: rowSpillBytes}
		}},
		Closeout: CloseoutDeps{HintConfig: loadCoordinatorTestHintConfig(t)},
		Tools: ToolsDeps{
			PolicyCode: stockPolicyCode, DataDir: dataDir, Invocations: h.ledger, OutputViews: h,
			CommitEvidenceToolResult: func(_ context.Context, _ string, _ *api.Session, tool string, _ map[string]any, content, _ string) (string, string, error) {
				h.observed = append(h.observed, content)
				return tool + "#1", content, nil
			},
			CommitProgramObservation: func(_ context.Context, _, tool string, _ *api.CommandProgramReceipt, content string) (string, error) {
				h.observed = append(h.observed, content)
				return tool + "#1", nil
			},
			RecordSourceRunEvidence: func(context.Context, string, *api.Session, string, tools.SourceRunCapture) { h.sourceRuns++ },
			ResolveEvidenceHandleFull: func(_ context.Context, _, _, _ string, size int64) bool {
				return len(h.observed) > 0 && int64(len(h.observed[len(h.observed)-1])) == size
			},
		},
		Projection: ProjectionDeps{
			RedactMessageForStorage: testStorageRedactor,
			AppendMessages: func(_ context.Context, _ string, msgs ...api.Message) error {
				h.rows = append(h.rows, msgs...)
				return nil
			},
			AppendSettledResult: func(_ context.Context, _ string, msg api.Message, settle func(*sql.Tx) error) (api.Message, error) {
				if err := settle(nil); err != nil {
					return msg, err
				}
				h.rows = append(h.rows, msg)
				return msg, nil
			},
		},
	}
	for _, change := range adjust {
		change(&deps)
	}
	h.loop = NewPromptLoopForTest(deps)
	return h
}

// outcome is a finished call whose result has not been committed.
func (h *rowHarness) outcome(t *testing.T, tool, content string, origin api.MessageOrigin, captures toolCaptures) toolCallOutcome {
	t.Helper()
	call := api.ToolCall{ID: "call-1", Name: tool, Args: map[string]any{"path": ".env"}}
	run := toolInvocation{
		content: content, invoked: true, captures: captures,
		facts:   guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeCompleted},
		receipt: &api.InvocationReceipt{ID: uuid.NewString(), Tool: tool, ToolCallID: call.ID, Status: api.InvocationStatusRunning, StartedAt: time.Now().UTC().Round(0)},
	}
	msg := h.loop.Tools.composeToolResultMessage(t.Context(), h.sess.ID, call, "assistant-1", origin, &run)
	run, err := h.loop.Tools.planSettlement(run, api.InvocationStatusCompleted, "attempt", msg.ID, "")
	testutil.FailErr(t, "plan the settlement", err)
	out := toolCallOutcome{toolName: tool, toolArgs: call.Args, toolMsg: msg, toolCtx: &tools.ToolContext{Host: tools.InvocationHost{SessionOutputDir: h.hostDir}}, observed: true, handleEligible: true}
	return out.withReceipt(run)
}

// commit stores out alone or as one call of a parallel batch and returns the
// message the model reads next.
func (h *rowHarness) commit(t *testing.T, out *toolCallOutcome, parallel bool) (api.Message, error) {
	t.Helper()
	if !parallel {
		history, err := h.loop.Batch.persistClassifiedToolOutcome(t.Context(), h.sess.ID, h.sess, nil, out, &h.last, h.st)
		if err != nil {
			return api.Message{}, err
		}
		return history[len(history)-1], nil
	}
	batch := newParallelBatchCommit(nil, []api.ToolCall{{ID: "call-1"}}, &h.last, nil, 0, h.st, h.sess, h.sess.ID)
	h.loop.Batch.appendParallelResult(t.Context(), batch, out)
	history, _, _, err := h.loop.Batch.applyParallelToolOutcomes(t.Context(), []toolCallOutcome{*out}, batch)
	if err != nil {
		return api.Message{}, err
	}
	return history[len(history)-1], nil
}

func (h *rowHarness) reset() {
	h.observed, h.rows, h.ledger.recorded, h.sourceRuns, h.published = nil, nil, nil, 0, nil
}

// resultText is count bytes of line-addressable text.
func resultText(count int) string {
	line := strings.Repeat("x", 63) + "\n"
	return strings.Repeat(line, count/len(line)+1)[:count]
}

// resultJSON is a program's result with an output of count bytes.
func resultJSON(t *testing.T, count int) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{"program_id": "program-1", "state": "completed", "status": 0, "stdout": resultText(count), "stderr": ""})
	testutil.FailErr(t, "encode the result", err)
	return string(data)
}

// resultPage is a survey page of entries holding about count bytes.
func resultPage(t *testing.T, count int) string {
	t.Helper()
	entries := []map[string]any{}
	for i := range max(1, count/80) {
		entries = append(entries, map[string]any{"path": resultText(40)[:40] + "/" + strconv.Itoa(i), "type": "file"})
	}
	data, err := json.Marshal(map[string]any{
		"results": entries, "offset": 0,
		"receipt": map[string]any{"tool": "find", "paths_touched": len(entries), "bytes_returned": count, "truncated": false},
	})
	testutil.FailErr(t, "encode the page", err)
	return string(data)
}

// retains reports whether a retained file holds content whole, as written or
// in the line-addressable rendering retention prefers.
func retains(t *testing.T, hostDir, content string) bool {
	t.Helper()
	rendered := tooloutput.LineAddressableToolJSON(content)
	found := false
	_ = filepath.WalkDir(hostDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || found {
			return nil //nolint:nilerr // a missing folder retains nothing
		}
		raw, err := os.ReadFile(path)
		testutil.FailErr(t, "read a retained file", err)
		data, err := zstdcodec.Decompress(raw)
		found = err == nil && (string(data) == content || string(data) == rendered)
		return nil
	})
	return found
}
