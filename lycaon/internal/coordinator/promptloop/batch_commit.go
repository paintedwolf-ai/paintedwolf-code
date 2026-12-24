package promptloop

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/tooloutput"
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
