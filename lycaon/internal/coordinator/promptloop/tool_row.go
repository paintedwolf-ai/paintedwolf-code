package promptloop

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/pkg/api"
)

// resultRow is one tool result as it is stored and as the model reads it.
type resultRow struct {
	stored api.Message
	// raw holds the unredacted text the next secret decision reads, nil when
	// redaction changed nothing.
	raw *api.Message
	// tags leads the text with the row's evidence handles.
	tags string
	// content is the stored text after its tags.
	content string
	// pinned keeps the row's visibility when a notice code is added.
	pinned bool
	// handle returns observed, the text the evidence was recorded from.
	handle, observed string
}

func messageText(msg api.Message) string {
	if msg.ToolResult != nil && strings.TrimSpace(msg.ToolResult.Content) != "" {
		return msg.ToolResult.Content
	}
	return msg.Content
}

func withMessageText(msg api.Message, content string) api.Message {
	msg.Content = content
	if msg.ToolResult != nil {
		result := *msg.ToolResult
		result.Content = content
		msg.ToolResult = &result
	}
	return msg
}

func (r *resultRow) tagged(content string) string {
	if r.tags == "" {
		return content
	}
	return strings.TrimSpace(r.tags + strings.TrimSpace(content))
}

func (r *resultRow) write(content string) {
	r.content = content
	r.stored = withMessageText(r.stored, r.tagged(content))
}

// shown is the message the model reads next: the raw copy while a secret
// decision needs it, the stored row otherwise.
func (r *resultRow) shown() api.Message { return transientMessageFromStored(r.stored, r.raw) }

func (r *resultRow) within(maxBytes int) bool {
	return transcript.ProjectsWithin(r.stored, maxBytes) && (r.raw == nil || transcript.ProjectsWithin(r.shown(), maxBytes))
}

// showStored gives the model the stored text; raw arguments stay for the
// secret decision.
func (r *resultRow) showStored() {
	if r.raw == nil {
		return
	}
	raw := withMessageText(*r.raw, r.stored.Content)
	raw.HostSecretRedaction = r.stored.HostSecretRedaction
	r.raw = &raw
}

// commitToolOutcome records a finished call: its evidence first, then its
// receipt and its row together. The row is complete, with its handle, its tags
// and its settled receipt, before it is measured, and what is measured is what
// is stored and shown. A stop between the two leaves a running receipt, which
// recovery closes and answers.
func (l *toolBatch) commitToolOutcome(ctx context.Context, sessionID string, sess *api.Session, out *toolCallOutcome, st *promptLoopTurnState) error {
	ctx = context.WithoutCancel(ctx)
	if out.toolCtx != nil {
		ctx, _ = withToolOccurrenceContext(ctx, sess, *out.toolCtx)
	}
	bindReviewResult(&out.toolMsg, st)
	row, err := l.observeToolRow(ctx, sessionID, sess, out, st)
	if err != nil {
		return err
	}
	// Refusing the text below does not undo the run it reports.
	if out.observed {
		l.Tools.recordSourceRunEvidence(ctx, sessionID, sess, out.toolName, out.run)
	}
	limit, err := l.fitToolRow(ctx, sessionID, sess, out, &row, st)
	if err != nil {
		return err
	}
	if err := l.storeToolRow(ctx, sessionID, sess, out, &row); err != nil {
		return err
	}
	out.committed = true
	out.persistedStored, out.persistedTransient = []api.Message{row.stored}, []*api.Message{row.raw}
	l.Projection.touchProgress(ctx, st)
	if !out.observed {
		return nil
	}
	l.Tools.designateProjectCover(ctx, sess, sessionID, row.stored.ToolResult)
	if row.stored.ToolResult != nil {
		l.Tools.recordReturnedText(ctx, sessionID, api.ToolCall{ID: row.stored.ToolResult.ToolCallID, Name: out.toolName}, out.run, limit)
	}
	if out.run.succeeded() && out.toolCtx != nil && l.Context.Deps.ToolObserved != nil {
		l.Context.Deps.ToolObserved(ctx, sess, *out.toolCtx, out.toolName)
	}
	return nil
}

// observeToolRow records the call's evidence from the whole redacted text and
// builds the row that names it.
func (l *toolBatch) observeToolRow(ctx context.Context, sessionID string, sess *api.Session, out *toolCallOutcome, st *promptLoopTurnState) (resultRow, error) {
	stored, raw := l.Projection.storageSafeMessage(ctx, out.toolMsg)
	row := resultRow{stored: stored, raw: raw, observed: messageText(stored), pinned: out.run.captures.pinsVisibility()}
	content, result := row.observed, stored.ToolResult
	var tagged []string
	switch {
	case result != nil && result.CommandProgram != nil:
		if l.Tools.Deps.CommitProgramObservation != nil {
			handle, err := l.Tools.Deps.CommitProgramObservation(ctx, sessionID, out.toolName, result.CommandProgram, row.observed)
			if err != nil {
				return row, fmt.Errorf("record %s program observation: %w", out.toolName, err)
			}
			row.handle = handle
		}
		tagged = row.addHandle()
	case out.handleEligible && sess != nil && l.Tools.Deps.CommitEvidenceToolResult != nil:
		artifactID := ""
		if result != nil && result.Visual != nil {
			artifactID = result.Visual.ID
		}
		handle, patched, err := l.Tools.Deps.CommitEvidenceToolResult(ctx, sessionID, sess, out.toolName, toolArgsForEnrich(stored, out.toolArgs), row.observed, artifactID)
		if err != nil {
			return row, fmt.Errorf("record %s evidence: %w", out.toolName, err)
		}
		if handle == "" {
			break
		}
		row.handle, content = handle, patched
		if artifactID != "" {
			// Evidence may have rewritten the JSON.
			content = visual.StampArtifactID(content, artifactID)
			result.Visual.EvidenceHandle = handle
		}
		row.addHandle()
		tagged = []string{handle}
	}
	coverage := st.noteDeliveryCoverage(out.run.captures.sourceDeliveries)
	row.tags = evidenceTags(tagged, coverage)
	row.write(withTagCoverage(content, coverage))
	if raw != nil {
		tagged := withMessageText(*raw, row.tagged(withTagCoverage(messageText(*raw), coverage)))
		row.raw = &tagged
	}
	return row, nil
}

// addHandle adds the recorded handle to the row's own and returns them all.
func (r *resultRow) addHandle() []string {
	if r.handle != "" {
		r.stored.EvidenceHandles = append(slices.Clone(r.stored.EvidenceHandles), r.handle)
	}
	return r.stored.EvidenceHandles
}

// fitToolRow makes the row fit the session's limit: whole, shortened with a
// notice, or refused. A row still over the limit is a host error.
func (l *toolBatch) fitToolRow(ctx context.Context, sessionID string, sess *api.Session, out *toolCallOutcome, row *resultRow, st *promptLoopTurnState) (agentpresence.OutputLimit, error) {
	maxBytes, maxSpillBytes := l.toolResultLimits(ctx, sess)
	if maxBytes > 0 && tooloutput.IsOverlayPromoteTool(out.toolName) {
		maxBytes = tooloutput.OverlayToolResultMaxBytes(maxBytes)
	}
	var limit agentpresence.OutputLimit
	switch {
	case maxBytes <= 0 || row.within(maxBytes):
	case transcript.ProjectsWithin(row.stored, maxBytes):
		row.showStored()
	default:
		fit := l.shortenToolRow(ctx, sessionID, sess, out, row, maxBytes, maxSpillBytes)
		limit = fit.limit
		if fit.reject != nil {
			// A result that already is a refusal keeps its own code.
			if !out.refused() {
				call, toolCtx := out.call()
				l.refuseToolRow(ctx, sessionID, sess, out, row, l.Tools.refuseOutputDelivery(ctx, sess, call, toolCtx, out.run, fit.reject.Code, fit.reject.Data), st)
			}
			row.raw = nil
			if !transcript.ProjectsWithin(row.stored, maxBytes) {
				if err := cutRefusal(row, l.Tools.rowCode(ctx, sessionID, row, fit), maxBytes); err != nil {
					return limit, err
				}
			}
		}
	}
	if l.compactToolWireOnCommit(ctx, sess, out.toolName, &row.stored) {
		limit = agentpresence.OutputLimit{Spilled: true}
	}
	if maxBytes > 0 && !row.within(maxBytes) {
		return limit, oversizedRowError(row.shown(), maxBytes)
	}
	return limit, nil
}

// refused reports a call whose result already is a refusal or a host fault.
func (out *toolCallOutcome) refused() bool {
	return out.endTurn != nil || out.toolMsg.ToolResult == nil || out.toolMsg.ToolResult.Outcome == api.ToolResultOutcomeRejected
}

// call is the finished call and the context it ran in.
func (out *toolCallOutcome) call() (api.ToolCall, tools.ToolContext) {
	call := api.ToolCall{ID: out.toolMsg.ToolResult.ToolCallID, Name: out.toolName, Args: out.toolArgs}
	if out.toolCtx == nil {
		return call, tools.ToolContext{}
	}
	return call, *out.toolCtx
}

// rowCode is the code a row is cut to: its own, or the refusal's.
func (l *toolInvocations) rowCode(ctx context.Context, sessionID string, row *resultRow, fit outputFit) policycode.Code {
	if result := row.stored.ToolResult; result != nil && len(result.Codes) > 0 {
		return l.storedCode(ctx, sessionID, result.Codes[0])
	}
	return fit.reject.Code
}

// refuseToolRow replaces a result that cannot be shortened with a refusal. The
// call ran and its evidence stands, so the row keeps its handles.
func (l *toolBatch) refuseToolRow(ctx context.Context, sessionID string, sess *api.Session, out *toolCallOutcome, row *resultRow, run toolInvocation, st *promptLoopTurnState) {
	call, _ := out.call()
	refused := l.settleRejectedInvocation(ctx, sess, sessionID, call, out.toolMsg.ToolResult.AssistantMessageID, run)
	refused.index, refused.toolArgs, refused.toolCtx = out.index, out.toolArgs, out.toolCtx
	refused.toolMsg.CreatedAt = out.toolMsg.CreatedAt
	*out = refused
	bindReviewResult(&out.toolMsg, st)
	handles := row.stored.EvidenceHandles
	row.stored, _ = l.Projection.storageSafeMessage(ctx, out.toolMsg)
	row.stored.EvidenceHandles = handles
	row.write(messageText(row.stored))
}

// storeToolRow writes the receipt and the row in one transaction. When the
// ledger refuses the receipt neither is stored, and a host fault answers the
// call without a settlement: its receipt stays open for recovery to close.
func (l *toolBatch) storeToolRow(ctx context.Context, sessionID string, sess *api.Session, out *toolCallOutcome, row *resultRow) error {
	receipt := out.run.receipt
	if receipt == nil || l.Tools.Deps.Invocations == nil {
		return l.appendToolRow(ctx, sessionID, row)
	}
	var refused error
	stored, err := l.Projection.appendSettledResult(ctx, sessionID, row.stored, func(tx *sql.Tx) error {
		refused = l.Tools.Deps.Invocations.Record(ctx, tx, *receipt)
		return refused
	})
	if refused == nil {
		row.stored = stored
		return err
	}
	assistantMessageID := ""
	if out.toolMsg.ToolResult != nil {
		assistantMessageID = out.toolMsg.ToolResult.AssistantMessageID
	}
	fault := l.settlementHostFault(api.ToolCall{ID: receipt.ToolCallID, Name: out.toolName, Args: out.toolArgs}, assistantMessageID, out.run, refused)
	fault.index, fault.toolArgs, fault.toolCtx = out.index, out.toolArgs, out.toolCtx
	fault.toolMsg.CreatedAt = out.toolMsg.CreatedAt
	*out, *row = fault, resultRow{}
	row.stored, _ = l.Projection.storageSafeMessage(ctx, out.toolMsg)
	row.content = messageText(row.stored)
	if maxBytes, _ := l.toolResultLimits(ctx, sess); maxBytes > 0 && !transcript.ProjectsWithin(row.stored, maxBytes) {
		if err := cutRefusal(row, policycode.InvocationSettlementRefused, maxBytes); err != nil {
			return err
		}
	}
	return l.appendToolRow(ctx, sessionID, row)
}

func (l *toolBatch) appendToolRow(ctx context.Context, sessionID string, row *resultRow) error {
	rows := []api.Message{row.stored}
	err := l.Projection.persistStorageSafeMessages(ctx, sessionID, rows)
	row.stored = rows[0]
	return err
}

// evidenceTags renders the leading tags of handles with what each covered.
func evidenceTags(handles []string, coverage map[string]string) string {
	const text = "x"
	return strings.TrimSuffix(withTagCoverage(prependEvidenceHandles(text, handles), coverage), text)
}

func prependEvidenceHandles(content string, handles []string) string {
	for i := len(handles) - 1; i >= 0; i-- {
		if handle := strings.TrimSpace(handles[i]); handle != "" {
			content = guidance.PrependHandleTag(content, handle)
		}
	}
	return content
}
