package workercompletion

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/surveyreceipt"
	"github.com/lycaon/lycaon/internal/verification"
	"github.com/lycaon/lycaon/pkg/api"
)

// maxSummaryExcerptBytes bounds the summary excerpt in a completion digest.
const maxSummaryExcerptBytes = 600

// WorkerCompletionProof is structured host proof compiled from a worker child session.
type WorkerCompletionProof struct {
	ChangedPaths   []string                `json:"changed_paths,omitempty"`
	Changed        *api.ChangedPathSummary `json:"changed,omitempty"`
	WorkspaceDirty bool                    `json:"workspace_dirty,omitempty"`
	// ChangesInRecoveryFolder says that a stopped worker's changes are there and not in its result.
	ChangesInRecoveryFolder bool `json:"changes_in_recovery_folder,omitempty"`
	// ChangesInWorkspace says that they could not be moved there either and are still in its workspace.
	ChangesInWorkspace bool     `json:"changes_in_workspace,omitempty"`
	MutationTools      []string `json:"mutation_tools,omitempty"`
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
	WorkerJobID      string               `json:"-"`
	CheckID          string               `json:"check_id,omitempty"`
	IsCheck          bool                 `json:"is_check,omitempty"`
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

// maxSuggestedNextBytes bounds the suggested-next line in a completion digest.
const maxSuggestedNextBytes = 240

// BuildWorkerCompletionProof compiles host proof from child history.
func BuildWorkerCompletionProof(
	ctx context.Context,
	childMessages []api.Message,
	currentRevision SourceRevision,
) WorkerCompletionProof {
	proof := WorkerCompletionProof{
		MutationTools:      collectMutationTools(childMessages),
		SurveyTools:        collectSurveyTools(childMessages),
		ReceiptCount:       countSurveyReceipts(childMessages),
		VisualArtifactIDs:  CollectPresentableVisualArtifactIDs(childMessages),
		InvocationReceipts: collectInvocationReceipts(ctx, childMessages),
	}
	proof.SourceRevision = strings.TrimSpace(currentRevision.Revision)
	proof.SourceRootDigest = strings.TrimSpace(currentRevision.RootDigest)
	if report, _, ok := LastCompleteLegReport(childMessages); ok {
		proof.Verification = report.Verification
	}
	return proof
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

func collectMutationTools(msgs []api.Message) []string {
	seen := map[string]struct{}{}
	pending := map[string]string{}
	for _, msg := range msgs {
		switch msg.Role {
		case api.MessageRoleAssistant:
			pending = map[string]string{}
			for _, tc := range msg.ToolCalls {
				id := strings.TrimSpace(tc.ID)
				if id == "" {
					continue
				}
				pending[id] = strings.TrimSpace(tc.Name)
			}
		case api.MessageRoleTool:
			if msg.ToolResult == nil {
				continue
			}
			id := strings.TrimSpace(msg.ToolResult.ToolCallID)
			if id == "" {
				continue
			}
			name, ok := pending[id]
			if !ok {
				continue
			}
			delete(pending, id)
			if toolMessageFailed(msg) {
				continue
			}
			if toolcontract.CallChangedFiles(name, msg.ToolResult) {
				seen[name] = struct{}{}
			}
		case api.MessageRoleUser, api.MessageRoleSystem:
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	return out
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

func FormatWorkerDigest(agentType, worker, status, summary string, proof WorkerCompletionProof, report WorkerCompletionReport) string {
	var b strings.Builder
	agent := strings.TrimSpace(agentType)
	if agent == "" {
		agent = "worker"
	}
	fmt.Fprintf(&b, "Host worker digest — agent=%s status=%s", agent, strings.TrimSpace(status))
	if name := strings.TrimSpace(worker); name != "" {
		fmt.Fprintf(&b, " worker=%s", name)
	}
	b.WriteString("\n")
	report.Normalize()
	if report.LegStatus != "" {
		fmt.Fprintf(&b, "- Leg status: %s\n", report.LegStatus)
	}
	if summary := proof.EffectiveChangedSummary(); summary != nil {
		for _, line := range FormatChangedPathSummaryLines(*summary) {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	if len(report.FilesModified) > 0 || report.FilesModifiedOmitted > 0 {
		paths, omitted := BoundReportFilesModified(report.FilesModified, report.FilesModifiedOmitted)
		if len(paths) > 0 {
			fmt.Fprintf(&b, "- Files modified: %s", strings.Join(paths, ", "))
			if omitted > 0 {
				fmt.Fprintf(&b, " (+%d more)", omitted)
			}
			b.WriteByte('\n')
		} else if omitted > 0 {
			fmt.Fprintf(&b, "- Files modified: (%d omitted)\n", omitted)
		}
	}
	if len(report.ObjectivesMet) > 0 {
		items := report.ObjectivesMet
		if len(items) > 6 {
			items = items[:6]
		}
		fmt.Fprintf(&b, "- Objectives met: %s\n", strings.Join(items, "; "))
	}
	if len(report.RemainingRisk) > 0 {
		items := report.RemainingRisk
		if len(items) > 4 {
			items = items[:4]
		}
		fmt.Fprintf(&b, "- Remaining risk: %s\n", strings.Join(items, "; "))
	}
	if next := strings.TrimSpace(report.SuggestedNextTask); next != "" {
		next = runeclamp.FitBytes(next, maxSuggestedNextBytes)
		fmt.Fprintf(&b, "- Suggested next: %s\n", next)
	}
	if proof.WorkspaceDirty {
		b.WriteString("- Workspace: dirty")
		if s := proof.EffectiveChangedSummary(); s != nil && (s.Files+s.Directories) > 0 {
			fmt.Fprintf(&b, " (%d changed)", s.Files+s.Directories)
		}
		b.WriteByte('\n')
	}
	if len(proof.MutationTools) > 0 {
		fmt.Fprintf(&b, "- Mutation tools: %s\n", strings.Join(proof.MutationTools, ", "))
	}
	if proof.ReceiptCount > 0 || len(proof.SurveyTools) > 0 {
		fmt.Fprintf(&b, "- Survey receipts: %d", proof.ReceiptCount)
		if len(proof.SurveyTools) > 0 {
			fmt.Fprintf(&b, " (%s)", strings.Join(proof.SurveyTools, ", "))
		}
		b.WriteByte('\n')
	}
	if len(proof.VisualArtifactIDs) > 0 {
		ids := proof.VisualArtifactIDs
		if len(ids) > 6 {
			ids = ids[len(ids)-6:]
		}
		fmt.Fprintf(&b, "- Visual artifacts: %s\n", strings.Join(ids, ", "))
	}
	if len(report.EvidenceObligations) > 0 {
		for _, obligation := range report.EvidenceObligations {
			fmt.Fprintf(&b, "- Evidence obligation: %s=%s", obligation.Kind, obligation.Status)
			if len(obligation.EvidenceRefs) > 0 {
				fmt.Fprintf(&b, " (%s)", strings.Join(obligation.EvidenceRefs, ", "))
			}
			if obligation.Reason != "" {
				fmt.Fprintf(&b, " — %s", obligation.Reason)
			}
			b.WriteByte('\n')
		}
	}
	summary = strings.TrimSpace(summary)
	if summary != "" {
		summary = runeclamp.FitBytes(summary, maxSummaryExcerptBytes)
		fmt.Fprintf(&b, "- Summary excerpt: %s\n", summary)
	}
	return strings.TrimSpace(b.String())
}

func AppendWorkerDecisionDigest(digest string, req api.WorkerDecisionRequest) string {
	raw, err := json.Marshal(req)
	if err != nil {
		return digest
	}
	block := "last_worker_decision_request: " + string(raw)
	if strings.TrimSpace(digest) == "" {
		return block
	}
	return digest + "\n" + block
}
