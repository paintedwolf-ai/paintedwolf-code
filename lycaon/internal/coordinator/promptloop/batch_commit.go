package promptloop

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/datamark"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/pkg/api"
)

// persistClassifiedToolOutcome enriches one tool result and stores it.
func (l *toolBatch) persistClassifiedToolOutcome(
	ctx context.Context,
	sessionID string,
	sess *api.Session,
	history []api.Message,
	out toolCallOutcome,
	lastToolTS *time.Time,
	st *promptLoopTurnState,
) ([]api.Message, error) {
	ctx = context.WithoutCancel(ctx)
	stampCommitOrderTS(&out.toolMsg, lastToolTS)
	bindReviewResult(&out.toolMsg, st)
	stored, transient := l.Projection.storageSafeMessage(ctx, out.toolMsg)
	st.noteDeliveryCoverage(out.deliveries)
	if err := l.enrichToolRow(ctx, sessionID, sess, out.toolName, out.toolArgs, &stored, &transient, out.handleEligible, out.layout, out.outputBanner, st); err != nil {
		return history, err
	}
	history, err := l.Projection.appendStorageSafeMessages(ctx, sessionID, history, []api.Message{stored}, []*api.Message{transient}, st)
	if err != nil {
		return history, err
	}
	l.Projection.touchProgress(ctx, st)
	return history, nil
}

// enrichToolRow mints a result's evidence and compacts its wire form before
// the row is stored, so the result commits once and already tagged.
func (l *toolBatch) enrichToolRow(
	ctx context.Context,
	sessionID string,
	sess *api.Session,
	toolName string,
	args map[string]any,
	stored *api.Message,
	transient **api.Message,
	handleEligible bool,
	layout evidenceLayout,
	outputBanner string,
	st *promptLoopTurnState,
) error {
	if transient != nil && *transient != nil {
		layout.mcp = nil
	}
	if err := l.tagToolHandleOnCommit(ctx, sessionID, sess, toolName, toolArgsForEnrich(*stored, args), stored, handleEligible, layout); err != nil {
		return err
	}
	st.stateDeliveryCoverage(stored)
	l.compactToolWireOnCommit(ctx, sess, toolName, stored)
	if err := l.enforceCommittedToolWireCap(ctx, sess, toolName, stored, outputBanner); err != nil {
		return err
	}
	if transient != nil && *transient != nil {
		if err := l.enforceTransientToolWireCap(ctx, sess, toolName, stored, transient, outputBanner); err != nil {
			return err
		}
	}
	return nil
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
	ctx = context.WithoutCancel(ctx)
	if out.index >= 0 && out.index < len(commit.reserved) {
		out.toolMsg.CreatedAt = commit.reserved[out.index]
	} else {
		stampCommitOrderTS(&out.toolMsg, commit.lastToolTS)
	}
	bindReviewResult(&out.toolMsg, commit.st)
	stored, transient := l.Projection.storageSafeMessage(ctx, out.toolMsg)
	// Handles mint as calls finish, so a parallel batch numbers them in
	// completion order; the result is never stored untagged.
	commit.st.noteDeliveryCoverage(out.deliveries)
	if err := l.enrichToolRow(ctx, commit.sessionID, commit.sess, out.toolName, out.toolArgs, &stored, &transient, out.handleEligible, out.layout, out.outputBanner, commit.st); err != nil {
		return err
	}
	rows, transients := []api.Message{stored}, []*api.Message{transient}
	if err := l.Projection.persistStorageSafeMessages(ctx, commit.sessionID, rows); err != nil {
		return err
	}
	l.Projection.touchProgress(ctx, commit.st)
	out.committed = true
	commit.stored = append(commit.stored, out)
	out.persistedStored = rows
	out.persistedTransient = transients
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

// evidenceLayout carries the boundary and protocol offsets without retaining
// a second copy of the unscreened result.
type evidenceLayout struct {
	note     string
	endsLine bool
	mcp      *evidence.MCPContent
}

func (run *toolInvocation) evidenceLayout() evidenceLayout {
	if run.outputBanner != "" {
		return evidenceLayout{note: run.outputBanner}
	}
	return evidenceLayout{
		note:     run.feedback,
		endsLine: strings.HasSuffix(run.content, "\n"),
		mcp:      run.captures.mcpEvidence,
	}
}

func (layout evidenceLayout) body(content string, origin api.MessageOrigin) (string, bool) {
	if origin.IsExternallyAuthored() {
		if body, ok := datamark.Unwrap(content); ok {
			content = body
			if !layout.endsLine {
				content = strings.TrimSuffix(content, "\n")
			}
		}
	}
	if layout.note == "" {
		return content, true
	}
	if content == layout.note {
		return "", true
	}
	// A change to the note itself invalidates the boundary.
	return strings.CutSuffix(content, "\n\n"+layout.note)
}

// tagToolHandleOnCommit persists the evidence record and stamps the host handle on the tool result.
func (l *toolBatch) tagToolHandleOnCommit(ctx context.Context, sessionID string, sess *api.Session, toolName string, args map[string]any, msg *api.Message, eligible bool, layout evidenceLayout) error {
	if msg == nil {
		return nil
	}
	if msg.ToolResult != nil && msg.ToolResult.CommandProgram != nil {
		return l.tagProgramObservation(ctx, sessionID, toolName, msg)
	}
	if !eligible {
		return nil
	}
	content := msg.Content
	if msg.ToolResult != nil && strings.TrimSpace(msg.ToolResult.Content) != "" {
		content = msg.ToolResult.Content
	}
	evBody, ok := layout.body(content, msg.Origin)
	if !ok {
		return nil
	}
	handle := ""
	patchedBody := evBody
	if l.Tools.Deps.CommitEvidenceToolResult != nil && sess != nil {
		artifactID := ""
		if msg.ToolResult != nil && msg.ToolResult.Visual != nil {
			artifactID = msg.ToolResult.Visual.ID
		}
		var err error
		handle, patchedBody, err = l.Tools.Deps.CommitEvidenceToolResult(ctx, sessionID, sess, toolName, args, evidence.ToolOutput{
			Body: evBody,
			MCP:  layout.mcp,
		}, artifactID)
		if err != nil {
			return fmt.Errorf("record %s evidence: %w", toolName, err)
		}
	}
	if patchedBody != evBody {
		content = guidance.JoinBodyAndFeedback(patchedBody, layout.note)
	}
	if handle == "" {
		return nil
	}
	// Re-stamp artifact_id after evidence rewrites the JSON.
	if msg.ToolResult != nil && msg.ToolResult.Visual != nil {
		content = visual.StampArtifactID(content, msg.ToolResult.Visual.ID)
	}
	msg.Content = guidance.PrependHandleTag(content, handle)
	if msg.ToolResult != nil {
		msg.ToolResult.Content = guidance.PrependHandleTag(content, handle)
		if msg.ToolResult.Visual != nil {
			msg.ToolResult.Visual.EvidenceHandle = handle
		}
		// Evidence handles do not change structured outcome fields.
	}
	msg.EvidenceHandles = append(append([]string(nil), msg.EvidenceHandles...), handle)
	return nil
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

// compactToolWireOnCommit compacts payloads after evidence handles are minted.
func (l *toolBatch) compactToolWireOnCommit(ctx context.Context, sess *api.Session, toolName string, msg *api.Message) {
	if l == nil || msg == nil || l.Tools.Deps.CompactToolWire == nil {
		return
	}
	stampDietFieldsOnCommit(toolName, msg)
	content := msg.Content
	if msg.ToolResult != nil && strings.TrimSpace(msg.ToolResult.Content) != "" {
		content = msg.ToolResult.Content
	}
	out, meta := l.Tools.Deps.CompactToolWire(ctx, sess, toolName, content, compaction.CompactToolWireOpts{
		Diet:            msg.Diet,
		EvidenceHandles: append([]string(nil), msg.EvidenceHandles...),
	})
	msg.Content = out
	if msg.ToolResult != nil {
		msg.ToolResult.Content = out
	}
	msg.CompactedChunk = meta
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
