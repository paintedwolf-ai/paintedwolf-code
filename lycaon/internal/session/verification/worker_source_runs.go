package verification

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerSourceRuns reads a child's terminal command results from the evidence store.
func (m *Service) WorkerSourceRuns(ctx context.Context, sessionID string) ([]workercompletion.WorkerInvocationReceipt, error) {
	if m == nil || m.evidenceStore == nil || m.sessionStore == nil {
		return nil, errors.New("worker evidence store unavailable")
	}
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	root := m.EvidenceRootFor(sess)
	if root == "" {
		return nil, errors.New("worker evidence root unavailable")
	}
	runID := sessionID
	if parent := strings.TrimSpace(sess.ParentSessionID); parent != "" {
		runID, err = sessiontree.ResolveRoot(ctx, m.sessionStore, parent)
		if err != nil {
			return nil, err
		}
	}
	records, err := m.evidenceStore.ReadAll(ctx, root, runID, VerifySlot, evidence.GateTypeVerify)
	if err != nil {
		return nil, err
	}
	var out []workercompletion.WorkerInvocationReceipt
	for _, record := range records {
		owner, _ := record.Artifacts["session_id"].(string)
		id, _ := record.Artifacts["check_id"].(string)
		producer, _ := record.Artifacts["producer"].(string)
		if owner != sessionID || strings.TrimSpace(id) == "" || !toolcontract.IsClass(producer, toolcontract.ClassProgramExecution) {
			continue
		}
		var jobID string
		if raw, present := record.Artifacts["worker_job_id"]; present {
			value, ok := raw.(string)
			if !ok || value == "" || strings.TrimSpace(value) != value {
				return nil, errors.New("invalid worker job in check record")
			}
			jobID = value
		}
		command, _ := record.Artifacts["command"].(string)
		cwd, _ := record.Artifacts["cwd"].(string)
		revision, _ := record.Artifacts["source_revision"].(string)
		root, _ := record.Artifacts["source_root_digest"].(string)
		isCheck, _ := record.Artifacts["is_check"].(bool)
		out = append(out, workercompletion.WorkerInvocationReceipt{
			ID: "source-run:" + id, WorkerJobID: jobID, CheckID: id, Tool: producer, Command: command, Cwd: cwd, IsCheck: isCheck,
			Status: api.InvocationStatusCompleted, EvidenceKind: "source_run", Verdict: record.GateVerdict,
			SourceRevision: revision, SourceRootDigest: root,
		})
	}
	return out, nil
}
