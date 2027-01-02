package workercompletion

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/surveyreceipt"
	"github.com/lycaon/lycaon/internal/verification"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	// RoundChangesNone states that host observation found no file changes in this round.
	RoundChangesNone = "changed no files"
	// RoundChangesUnknown states that host observation of file changes failed.
	RoundChangesUnknown = "changes not known"
)

// WorkerCompletionProof is structured host proof compiled from a worker child session.
type WorkerCompletionProof struct {
	ChangedPaths   []string                `json:"changed_paths,omitempty"`
	Changed        *api.ChangedPathSummary `json:"changed,omitempty"`
	WorkspaceDirty bool                    `json:"workspace_dirty,omitempty"`
	// RoundChanges states the host's file-change observation when no changed-path
	// summary is present (e.g. "changed no files" or "changes not known").
	RoundChanges string `json:"round_changes,omitempty"`
	// ChangesInRecoveryFolder says that a stopped worker's changes are there and not in its result.
	ChangesInRecoveryFolder bool `json:"changes_in_recovery_folder,omitempty"`
	// ChangesInWorkspace says that they could not be moved there either and are still in its workspace.
	ChangesInWorkspace bool     `json:"changes_in_workspace,omitempty"`
	SurveyTools        []string `json:"survey_tools,omitempty"`
	ReceiptCount       int      `json:"receipt_count,omitempty"`
	// VisualArtifactIDs excludes live recordings.
	VisualArtifactIDs []string `json:"visual_artifact_ids,omitempty"`
	// InvocationReceipts retain observed validation outcomes.
	InvocationReceipts []WorkerInvocationReceipt `json:"invocation_receipts,omitempty"`
	// SourceRevision identifies the source content whose changed paths are reported.
	SourceRevision   string                   `json:"source_revision,omitempty"`
	SourceRootDigest string                   `json:"source_root_digest,omitempty"`
	DeclaredCommand  *string                  `json:"declared_command,omitempty"`
	Verification     *verification.Assessment `json:"verification,omitempty"`
}

// SourceRevision identifies host-observed source content within a workspace root.
type SourceRevision struct {
	Revision   string
	RootDigest string
}

// WorkerInvocationReceipt is a host-observed terminal receipt.
type WorkerInvocationReceipt struct {
	WorkerJobID string `json:"-"`
	CheckID     string `json:"check_id,omitempty"`
	IsCheck     bool   `json:"is_check,omitempty"`
	// Delivery marks the worker's delivery, which stands for its own inspection.
	Delivery         bool                 `json:"delivery,omitempty"`
	Command          string               `json:"command,omitempty"`
	Cwd              string               `json:"cwd,omitempty"`
	ID               string               `json:"id"`
	Tool             string               `json:"tool"`
	Status           api.InvocationStatus `json:"status"`
	EvidenceKind     string               `json:"evidence_kind"`
	EvidenceRef      string               `json:"evidence_ref,omitempty"`
	Verdict          string               `json:"verdict,omitempty"`
	SourceRevision   string               `json:"source_revision,omitempty"`
	SourceRootDigest string               `json:"source_root_digest,omitempty"`
}

// BuildWorkerCompletionProof compiles host proof from child history.
// delivery is what the worker's job delivered, or nothing.
func BuildWorkerCompletionProof(
	ctx context.Context,
	childMessages []api.Message,
	delivery *workerdeliveries.Delivery,
	currentRevision SourceRevision,
) WorkerCompletionProof {
	proof := WorkerCompletionProof{
		SurveyTools:        collectSurveyTools(childMessages),
		ReceiptCount:       countSurveyReceipts(childMessages),
		VisualArtifactIDs:  CollectPresentableVisualArtifactIDs(childMessages),
		InvocationReceipts: collectInvocationReceipts(ctx, childMessages),
	}
	proof.SourceRevision = strings.TrimSpace(currentRevision.Revision)
	proof.SourceRootDigest = strings.TrimSpace(currentRevision.RootDigest)
	if delivery != nil {
		proof.InvocationReceipts = withDelivery(proof.InvocationReceipts, delivery)
		proof.Verification = ReportFromWire(delivery.Report.Report).Verification
	}
	return proof
}

// withDelivery marks the receipt of a call that did nothing but deliver. A
// command may do more, so its delivery gets a receipt of its own.
func withDelivery(receipts []WorkerInvocationReceipt, d *workerdeliveries.Delivery) []WorkerInvocationReceipt {
	for i, r := range receipts {
		if r.CheckID == d.ToolCallID && !toolcontract.IsClass(r.Tool, toolcontract.ClassProgramExecution) {
			receipts[i].Delivery = true
			return receipts
		}
	}
	return append(receipts, WorkerInvocationReceipt{
		ID: "delivery:" + d.ToolCallID, Delivery: true, Status: api.InvocationStatusCompleted,
		SourceRevision: d.SourceRevision, SourceRootDigest: d.SourceRootDigest,
	})
}

func collectInvocationReceipts(ctx context.Context, msgs []api.Message) []WorkerInvocationReceipt {
	seen := map[string]struct{}{}
	var out []WorkerInvocationReceipt
	for _, msg := range msgs {
		if msg.Role != api.MessageRoleTool || msg.ToolResult == nil || msg.ToolResult.Invocation == nil {
			continue
		}
		r := msg.ToolResult.Invocation
		if strings.TrimSpace(r.ID) == "" {
			continue
		}
		if _, ok := seen[r.ID]; ok {
			continue
		}
		seen[r.ID] = struct{}{}
		// The project's own check has no command here; the proof knows which it is.
		checked, isCheck := commandprogram.RecordedCheck(ctx, r.Tool, msg.ToolResult.ToolArgs, "")
		if !isCheck {
			checked = commandsurface.PrimaryCommandLine(msg.ToolResult.ToolArgs, nil)
		}
		out = append(out, WorkerInvocationReceipt{
			CheckID: r.ToolCallID,
			IsCheck: isCheck,
			Command: checked,
			Cwd:     receiptCwd(msg.ToolResult.ToolArgs),
			ID:      r.ID, Tool: r.Tool, Status: r.Status,
			EvidenceKind: r.Evidence.Kind, EvidenceRef: r.Evidence.Ref,
			// Receipts retain verdicts independently of rendered result bodies.
			Verdict:        r.SourceVerdict,
			SourceRevision: r.SourceRevision, SourceRootDigest: r.SourceRootDigest,
		})
	}
	return out
}

// WithSourceRuns projects a process's terminal result over its launch-only receipt.
func (p WorkerCompletionProof) WithSourceRuns(runs []WorkerInvocationReceipt) WorkerCompletionProof {
	// A launch can appear in the transcript while an older check exists only
	// in the terminal ledger. Preserve settlement order when joining them.
	last := make(map[string]int, len(runs))
	for i, run := range runs {
		if run.CheckID != "" && run.Verdict != "" {
			last[run.CheckID] = i
		}
	}
	if len(last) == 0 {
		return p
	}
	joined := make([]WorkerInvocationReceipt, 0, len(p.InvocationReceipts)+len(last))
	for _, receipt := range p.InvocationReceipts {
		if _, replaced := last[receipt.CheckID]; !replaced {
			joined = append(joined, receipt)
		}
	}
	for i, run := range runs {
		if index, ok := last[run.CheckID]; ok && index == i {
			joined = append(joined, run)
		}
	}
	p.InvocationReceipts = joined
	return p
}

func receiptCwd(args map[string]any) string {
	cwd, _ := args["cwd"].(string)
	if strings.TrimSpace(cwd) == "" {
		return "."
	}
	return strings.TrimSpace(cwd)
}

// CollectPresentableVisualArtifactIDs returns unique presentable stills.
func CollectPresentableVisualArtifactIDs(msgs []api.Message) []string {
	var ids []string
	seen := map[string]struct{}{}
	for _, msg := range msgs {
		if msg.Role != api.MessageRoleTool || toolMessageFailed(msg) {
			continue
		}
		if msg.ToolResult == nil || msg.ToolResult.Visual == nil {
			continue
		}
		v := msg.ToolResult.Visual
		id := strings.TrimSpace(v.ID)
		if id == "" || !api.PresentableStillVisualMime(v.Mime) {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return ids
}

func collectSurveyTools(msgs []api.Message) []string {
	seen := map[string]struct{}{}
	for _, msg := range msgs {
		if msg.Role != api.MessageRoleTool || toolMessageFailed(msg) {
			continue
		}
		if r, ok := surveyreceipt.Parse(msg.Content); ok {
			if name := strings.TrimSpace(r.Tool); name != "" {
				seen[name] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	return out
}

func countSurveyReceipts(msgs []api.Message) int {
	n := 0
	for _, msg := range msgs {
		if msg.Role != api.MessageRoleTool || toolMessageFailed(msg) {
			continue
		}
		if _, ok := surveyreceipt.Parse(msg.Content); ok {
			n++
		}
	}
	return n
}
