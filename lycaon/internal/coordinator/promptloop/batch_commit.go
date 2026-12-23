package promptloop

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/pkg/api"
)

// persistClassifiedToolOutcome commits one tool result and adds it to history.
func (l *toolBatch) persistClassifiedToolOutcome(
	ctx context.Context,
	sessionID string,
	sess *api.Session,
	history []api.Message,
	out *toolCallOutcome,
	lastToolTS *time.Time,
	st *promptLoopTurnState,
) ([]api.Message, error) {
	stampCommitOrderTS(&out.toolMsg, lastToolTS)
	if err := l.commitToolOutcome(ctx, sessionID, sess, out, st); err != nil {
		return history, err
	}
	return foldStorageSafeMessages(history, out.persistedStored, out.persistedTransient, st), nil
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
	limit, err := l.fitToolRow(ctx, sessionID, sess, out, &row, st)
	if err != nil {
		return err
	}
	if out.observed {
		l.Tools.recordSourceRunEvidence(ctx, sessionID, sess, out.toolName, out.run)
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
func (l *toolBatch) observeToolRow(ctx context.Context, sessionID string, sess *api.Session, out *toolCallOutcome, st *promptLoopTurnState) (toolRow, error) {
	stored, raw := l.Projection.storageSafeMessage(ctx, out.toolMsg)
	row := toolRow{stored: stored, raw: raw, observed: messageText(stored), pinned: out.run.captures.pinsVisibility()}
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
func (r *toolRow) addHandle() []string {
	if r.handle != "" {
		r.stored.EvidenceHandles = append(slices.Clone(r.stored.EvidenceHandles), r.handle)
	}
	return r.stored.EvidenceHandles
}

// fitToolRow makes the row fit the session's limit: whole, shortened with a
// notice, or refused. A row still over the limit is a host error.
func (l *toolBatch) fitToolRow(ctx context.Context, sessionID string, sess *api.Session, out *toolCallOutcome, row *toolRow, st *promptLoopTurnState) (agentpresence.OutputLimit, error) {
	maxBytes, maxSpillBytes := l.toolResultLimits(ctx, sess)
	if maxBytes > 0 && tooloutput.IsOverlayPromoteTool(out.toolName) {
		maxBytes = tooloutput.OverlayToolResultMaxBytes(maxBytes)
	}
	var limit agentpresence.OutputLimit
	switch {
	case maxBytes <= 0 || row.within(maxBytes):
	case projectsWithin(row.stored, maxBytes):
		row.showStored()
	default:
		fit := l.shortenToolRow(ctx, sessionID, sess, out, row, maxBytes, maxSpillBytes)
		limit = fit.limit
		if fit.reject != nil {
			if err := l.refuseToolRow(ctx, sessionID, sess, out, row, fit.reject, maxBytes, st); err != nil {
				return limit, err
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

// refuseToolRow replaces a result that cannot be shortened with a refusal. The
// call ran and its evidence stands, so the row keeps its handles. A result that
// already is a refusal keeps its own code and is cut to it.
func (l *toolBatch) refuseToolRow(ctx context.Context, sessionID string, sess *api.Session, out *toolCallOutcome, row *toolRow, reject *toolrejection.ToolReject, maxBytes int, st *promptLoopTurnState) error {
	code := reject.Code
	if result := out.toolMsg.ToolResult; result != nil && len(result.Codes) > 0 && (out.endTurn != nil || result.Outcome == api.ToolResultOutcomeRejected) {
		code = l.Tools.storedCode(ctx, sessionID, result.Codes[0])
	} else if result != nil {
		call := api.ToolCall{ID: out.toolMsg.ToolResult.ToolCallID, Name: out.toolName, Args: out.toolArgs}
		var toolCtx tools.ToolContext
		if out.toolCtx != nil {
			toolCtx = *out.toolCtx
		}
		run := l.Tools.refuseOutputDelivery(ctx, sess, call, toolCtx, out.run, reject.Code, reject.Data)
		refused := l.settleRejectedInvocation(ctx, sess, sessionID, call, out.toolMsg.ToolResult.AssistantMessageID, run)
		refused.index, refused.toolArgs, refused.toolCtx = out.index, out.toolArgs, out.toolCtx
		refused.toolMsg.CreatedAt = out.toolMsg.CreatedAt
		*out = refused
		bindReviewResult(&out.toolMsg, st)
		handles := row.stored.EvidenceHandles
		row.stored, row.raw = l.Projection.storageSafeMessage(ctx, out.toolMsg)
		row.stored.EvidenceHandles = handles
		row.write(messageText(row.stored))
	}
	row.raw = nil
	if projectsWithin(row.stored, maxBytes) {
		return nil
	}
	return cutRefusal(row, code, maxBytes)
}

// storeToolRow writes the receipt and the row in one transaction. When the
// ledger refuses the receipt neither is stored, and a host fault answers the
// call without a settlement: its receipt stays open for recovery to close.
func (l *toolBatch) storeToolRow(ctx context.Context, sessionID string, sess *api.Session, out *toolCallOutcome, row *toolRow) error {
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
	*out, *row = fault, toolRow{}
	row.stored, _ = l.Projection.storageSafeMessage(ctx, out.toolMsg)
	row.content = messageText(row.stored)
	if maxBytes, _ := l.toolResultLimits(ctx, sess); maxBytes > 0 && !projectsWithin(row.stored, maxBytes) {
		if err := cutRefusal(row, policycode.InvocationSettlementRefused, maxBytes); err != nil {
			return err
		}
	}
	return l.appendToolRow(ctx, sessionID, row)
}

func (l *toolBatch) appendToolRow(ctx context.Context, sessionID string, row *toolRow) error {
	rows := []api.Message{row.stored}
	err := l.Projection.persistStorageSafeMessages(ctx, sessionID, rows)
	row.stored = rows[0]
	return err
}

func toolArgsForEnrich(msg api.Message, args map[string]any) map[string]any {
	if msg.ToolResult != nil && msg.ToolResult.ToolArgs != nil {
		return msg.ToolResult.ToolArgs
	}
	return args
}

type parallelBatchCommit struct {
	mu                   sync.Mutex
	history              []api.Message
	reserved             []time.Time
	lastToolTS           *time.Time
	turnTools            []string
	taskEnqueuedThisTurn int
	st                   *promptLoopTurnState
	sess                 *api.Session
	sessionID            string
	// stored holds results in the order they were stored, which is the order a
	// reload reads them.
	stored []*toolCallOutcome
}

func reserveCommitTimestamps(n int, last *time.Time) []time.Time {
	out := make([]time.Time, n)
	for i := range out {
		var msg api.Message
		stampCommitOrderTS(&msg, last)
		out[i] = msg.CreatedAt
	}
	return out
}

func newParallelBatchCommit(
	history []api.Message,
	run []api.ToolCall,
	lastToolTS *time.Time,
	turnTools []string,
	taskEnqueuedThisTurn int,
	st *promptLoopTurnState,
	sess *api.Session,
	sessionID string,
) *parallelBatchCommit {
	return &parallelBatchCommit{
		history:              history,
		reserved:             reserveCommitTimestamps(len(run), lastToolTS),
		lastToolTS:           lastToolTS,
		turnTools:            turnTools,
		taskEnqueuedThisTurn: taskEnqueuedThisTurn,
		st:                   st,
		sess:                 sess,
		sessionID:            sessionID,
	}
}

func (l *toolBatch) appendParallelResult(
	ctx context.Context,
	commit *parallelBatchCommit,
	out *toolCallOutcome,
) {
	if commit == nil || out == nil {
		return
	}
	if out.err != nil || strings.TrimSpace(out.toolMsg.ID) == "" {
		return
	}
	commit.mu.Lock()
	defer commit.mu.Unlock()
	if err := l.appendParallelOutcomeLocked(ctx, commit, out); err != nil {
		out.err = err
	}
}

func (l *toolBatch) appendParallelOutcomeLocked(
	ctx context.Context,
	commit *parallelBatchCommit,
	out *toolCallOutcome,
) error {
	if out.index >= 0 && out.index < len(commit.reserved) {
		out.toolMsg.CreatedAt = commit.reserved[out.index]
	} else {
		stampCommitOrderTS(&out.toolMsg, commit.lastToolTS)
	}
	// Handles mint as calls finish, so a parallel batch numbers them in
	// completion order; the result is never stored untagged.
	if err := l.commitToolOutcome(ctx, commit.sessionID, commit.sess, out, commit.st); err != nil {
		return err
	}
	commit.stored = append(commit.stored, out)
	commit.turnTools = l.settleToolRow(ctx, commit.sess, commit.sessionID, out.toolName, commit.turnTools, commit.st)
	if out.taskCommitted {
		commit.taskEnqueuedThisTurn++
	}
	return nil
}

func (l *toolBatch) finishParallelToolOutcomes(
	ctx context.Context,
	commit *parallelBatchCommit,
	outcomes []toolCallOutcome,
) error {
	if commit == nil {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	commit.mu.Lock()
	defer commit.mu.Unlock()
	for i := range outcomes {
		out := &outcomes[i]
		if out.err != nil || strings.TrimSpace(out.toolMsg.ID) == "" {
			continue
		}
		if !out.committed {
			if err := l.appendParallelOutcomeLocked(ctx, commit, out); err != nil {
				return err
			}
		}
	}
	// Live history takes the stored order, so the next request sees what a
	// reload would.
	for _, out := range commit.stored {
		commit.history = foldStorageSafeMessages(commit.history, out.persistedStored, out.persistedTransient, commit.st)
	}
	commit.stored = nil
	return nil
}

// stampCommitOrderTS assigns monotonically increasing timestamps in call order;
// parallel results are stored, and take handles, as they finish.
func stampCommitOrderTS(msg *api.Message, last *time.Time) {
	now := time.Now().UTC()
	if !now.After(*last) {
		now = last.Add(time.Microsecond)
	}
	*last = now
	msg.CreatedAt = now
}

// stampDietFieldsOnCommit sets durable Message diet stamps from machine producers.
func stampDietFieldsOnCommit(toolName string, msg *api.Message) {
	if msg == nil {
		return
	}
	content := msg.Content
	if msg.ToolResult != nil && strings.TrimSpace(msg.ToolResult.Content) != "" {
		content = msg.ToolResult.Content
	}
	if !tooloutput.IsOverlayPromoteTool(toolName) {
		return
	}
	var codes []string
	if msg.ToolResult != nil {
		codes = msg.ToolResult.Codes
	}
	if compaction.IsOverlayPromoteConflictProtected(content, codes) {
		msg.Diet = &api.MessageDiet{Stamp: compaction.DietStampPreserveStructure, Source: api.MessageDietSourceOverlayMerge}
	}
}

// compactToolWireOnCommit compacts a tagged row and reports whether it did.
func (l *toolBatch) compactToolWireOnCommit(ctx context.Context, sess *api.Session, toolName string, msg *api.Message) bool {
	if l.Tools.Deps.CompactToolWire == nil {
		return false
	}
	stampDietFieldsOnCommit(toolName, msg)
	content, meta := l.Tools.Deps.CompactToolWire(ctx, sess, toolName, messageText(*msg), compaction.CompactToolWireOpts{
		Diet:            msg.Diet,
		EvidenceHandles: slices.Clone(msg.EvidenceHandles),
	})
	*msg = withMessageText(*msg, content)
	msg.CompactedChunk = meta
	return meta != nil
}

// retrievalSourceLabel formats host-observed retrieval attribution.
func retrievalSourceLabel(tool, observed string) string {
	label := strings.TrimSpace(tool)
	if label == "" {
		label = "retrieval"
	}
	// Redirects use only the handler's observed destination.
	detail := strings.TrimSpace(observed)
	if detail == "" {
		return label
	}
	return label + " · " + detail
}

// touchProgress records that the running turn accounted a model response or
// a tool result, so its worker reads as progressing, not quiet.
func (p *turnProjection) touchProgress(ctx context.Context, st *promptLoopTurnState) {
	if p == nil || p.Deps.TouchTurnProgress == nil || st == nil || st.turnID == "" {
		return
	}
	if err := p.Deps.TouchTurnProgress(ctx, st.turnID); err != nil {
		slog.WarnContext(ctx, "record turn progress", "turn_id", st.turnID, "error", err)
	}
}
