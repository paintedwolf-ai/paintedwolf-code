package promptloop

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/datamark"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/pkg/api"
)

func (l *toolInvocations) composeToolResultMessage(
	ctx context.Context,
	sessionID string,
	call api.ToolCall,
	assistantMessageID string,
	origin api.MessageOrigin,
	run *toolInvocation,
) api.Message {
	result := guidance.ComposeToolResult(run.content, run.facts)
	if result != nil {
		if refusal := run.captures.programRefusal; refusal != nil {
			result.UiVisibility = api.ToolResultUiVisibilityNormal
			if refusal.BeforeAdmission {
				result.UiVisibility = l.storedCode(ctx, sessionID, refusal.Code).UIVisibility()
			}
		}
		result.Tool = call.Name
		result.ToolCallID = call.ID
		result.AssistantMessageID = strings.TrimSpace(assistantMessageID)
		result.ToolArgs = call.Args
		run.content = applyToolResultSidecars(ctx, l.Deps.VisualStore, l.rootSessionID(ctx, sessionID), sessionID, call.Name, run.content, result, run.captures)
	}
	// Metadata can rewrite content, so provenance framing comes last.
	content := run.content
	if origin.IsExternallyAuthored() && !datamark.Framed(content) {
		content = datamark.Frame(retrievalSourceLabel(call.Name, run.captures.retrievedFrom), content, time.Now().UTC())
	}
	if result != nil {
		result.Content = content
	}
	return api.Message{
		SourceContext:   run.captures.sourceContext,
		ID:              uuid.NewString(),
		Role:            api.MessageRoleTool,
		Origin:          origin,
		Authority:       api.ContentAuthorityNone,
		TrustTier:       api.ContentTrustTierUntrusted,
		Content:         content,
		EvidenceHandles: deliveryHandles(run.captures.sourceDeliveries),
		ToolResult:      result,
	}
}

func applyToolResultSidecars(
	ctx context.Context,
	store visual.Store,
	rootSessionID string,
	producerSessionID string,
	toolName, toolContent string,
	tr *api.ToolResult,
	captures toolCaptures,
) string {
	guidance.ApplyTaskDispatchMetadata(toolName, tr, captures.dispatch)
	tr.Instruction = captures.instruction
	tr.WorkerReport = captures.workerReport
	tr.DisplaySubject = captures.displaySubject
	tr.OverlayPromotion = captures.overlayPromotion
	if captures.completion != nil {
		completion := *captures.completion
		tr.Completion = &completion
	}
	tr.FileEdits, tr.FileEditsOmitted = captures.fileEdits, captures.fileEditsOmitted
	if captures.externalAccess != nil {
		tr.ExternalAccess = tools.ExternalAccessFromCapture(captures.externalAccess)
	}
	if captures.skill != nil {
		tr.Skill = captures.skill
	}
	if captures.process != nil {
		tr.Process = captures.process
	}
	if captures.programProgressPublished || (tr.Process != nil && tr.Process.Running) {
		tr.UiVisibility = api.ToolResultUiVisibilityNormal
	}
	if captures.verdict != nil {
		tr.Verdict = captures.verdict
	}
	if captures.commandProgram != nil {
		tr.CommandProgram = captures.commandProgram
	}
	if captures.pythonReceiptID != "" {
		tr.PythonReceiptID = captures.pythonReceiptID
	}
	if captures.listener != nil {
		tr.Listener = captures.listener
	}
	tr.CardFacts = captures.cardFacts
	if visualCap := captures.visual; visualCap != nil && store != nil && strings.TrimSpace(rootSessionID) != "" {
		stamped, err := visual.AttachToolResult(ctx, store, rootSessionID, producerSessionID, tr.ToolCallID, tr, visualCap, toolContent)
		if err != nil {
			return toolContent
		}
		toolContent = stamped
		// Visual artifacts stay visible when textual output is benign.
		if tr.Visual != nil {
			tr.UiVisibility = api.ToolResultUiVisibilityNormal
		}
	}
	return toolContent
}

func (l *toolInvocations) rootSessionID(ctx context.Context, sessionID string) string {
	if l.Context.Deps.RootSessionID == nil {
		return ""
	}
	return l.Context.Deps.RootSessionID(ctx, sessionID)
}

// designateProjectCover offers a delivered raster capture as the project's cover.
func (l *toolInvocations) designateProjectCover(ctx context.Context, sess *api.Session, sessionID string, result *api.ToolResult) {
	if l.Deps.DesignateProjectCover == nil || sess == nil || strings.TrimSpace(sess.ProjectID) == "" ||
		result == nil || result.Visual == nil || result.Outcome == api.ToolResultOutcomeRejected || !isCoverProducerTool(result.Tool) {
		return
	}
	artifact := result.Visual
	if (artifact.Source == api.VisualArtifactSourceCapture || artifact.Source == api.VisualArtifactSourceRender) && visual.IsRasterMime(artifact.Mime) {
		_ = l.Deps.DesignateProjectCover(ctx, sess.ProjectID, l.rootSessionID(ctx, sessionID), artifact.ID)
	}
}

func isCoverProducerTool(toolName string) bool {
	switch strings.TrimSpace(toolName) {
	case toolcontract.ToolCapturePage, toolcontract.ToolRenderView:
		return true
	default:
		return false
	}
}

func (l *toolInvocations) reloadHistoryAfterToolCompaction(ctx context.Context, sessionID string, sess *api.Session, surfaceID string, history []api.Message, st *promptLoopTurnState) ([]api.Message, error) {
	if l.Deps.CompactOversizedToolResults != nil {
		if err := l.Deps.CompactOversizedToolResults(ctx, sessionID, sess); err != nil {
			return history, err
		}
	}
	if l.Deps.ReloadHistory == nil {
		return history, nil
	}
	reloaded, err := l.Deps.ReloadHistory(ctx, sessionID, sess, surfaceID)
	if err != nil {
		return history, err
	}
	return st.applySecretStorageOverlays(reloaded), nil
}
