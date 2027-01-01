package history

import (
	"context"
	"log/slog"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/pkg/api"
)

// viewRepair brings a published view up to date after covered rows changed, so
// a correction costs the summary of its own page and not of the whole chat.
type viewRepair struct {
	transcript  Transcript
	compactions Compaction
	enrichment  *pendingEnrichment
	compactor   *compaction.SimpleCompactor
}

func (m *Service) viewRepair(compactor *compaction.SimpleCompactor) viewRepair {
	return viewRepair{transcript: m.transcriptStore, compactions: m.compactionStore, enrichment: &m.enrichment, compactor: compactor}
}

// run reports whether it published a repaired view. History stays readable
// without one, so a failure is logged and leaves the canonical rows in use.
func (r viewRepair) run(ctx context.Context, sess *api.Session) bool {
	repaired, err := r.publish(ctx, sess)
	if err != nil {
		slog.WarnContext(ctx, "compaction view not repaired", "session_id", sess.ID, "error", err)
	}
	return repaired
}

func (r viewRepair) publish(ctx context.Context, sess *api.Session) (bool, error) {
	view, ok, err := r.compactions.GetCompactionView(ctx, sess.ID)
	if err != nil || !ok || view.Generation < sess.CompactionGeneration {
		return false, err
	}
	current, err := r.compactions.CompactionViewCurrent(ctx, sess.ID, view.CoveredThroughOrd, view.CoveredThroughID, view.SourceSeq)
	if err != nil || current {
		return false, err
	}
	seq, err := r.compactions.TranscriptSeq(ctx, sess.ID)
	if err != nil {
		return false, err
	}
	ids, intact, err := r.compactions.CompactionSourceChanges(ctx, sess.ID, *view)
	if err != nil || !intact {
		return false, err
	}
	changed := make([]api.Message, 0, len(ids))
	for _, id := range ids {
		row, err := r.transcript.GetMessage(ctx, sess.ID, id)
		if err != nil {
			return false, err
		}
		changed = append(changed, row)
	}
	// The changed row has broken the sent prefix already, so the repair takes a
	// staged record with it, as a cut does.
	pending, _, err := compactionReader{transcript: r.transcript, compaction: r.compactions}.matchingPendingEnrichment(ctx, sess.ID, view)
	if err != nil {
		return false, err
	}
	view.Messages = withCurrentRows(view.Messages, changed)
	if record := effectivePriorContinuation(view, pending); record != nil {
		repaired, err := r.compactor.WithoutOutdatedPages(ctx, record, changed, func(ctx context.Context, afterOrd, throughOrd int64, limit int) ([]api.Message, int64, error) {
			return readCoveredRows(ctx, r.transcript, sess.ID, afterOrd, throughOrd, limit)
		})
		if err != nil {
			return false, err
		}
		if err := putRecord(ctx, r.compactor, view, repaired); err != nil {
			return false, err
		}
	}
	view.Generation++
	view.SourceSeq = seq
	view.TokensAfter = compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(view.Messages))
	if err := r.compactions.PutCompactionView(ctx, sess.ID, *view); err != nil {
		return false, err
	}
	sess.CompactionGeneration = view.Generation
	r.enrichment.prefixReplaced(sess.ID)
	return true, nil
}

// withCurrentRows replaces the view's copies of changed rows with the rows as
// they are now, and drops those a prompt no longer shows.
func withCurrentRows(messages, changed []api.Message) []api.Message {
	byID := make(map[string]api.Message, len(changed))
	for _, row := range changed {
		byID[row.ID] = row
	}
	out := make([]api.Message, 0, len(messages))
	for _, row := range messages {
		if canonical, ok := byID[row.ID]; ok && row.Ord > 0 {
			if !api.IsPromptHistoryMessage(canonical) {
				continue
			}
			row = canonical
		}
		out = append(out, row)
	}
	return out
}

// readCoveredRows reads one page after afterOrd and no further than throughOrd,
// and names the first ordinal it left unread.
func readCoveredRows(ctx context.Context, transcript Transcript, sessionID string, afterOrd, throughOrd int64, limit int) ([]api.Message, int64, error) {
	if limit <= 0 {
		limit = UncompactedLimit
	}
	page, err := transcript.ReadMessageWindow(ctx, sessionID, messageview.MessageWindow{After: true, AfterOrd: afterOrd, Limit: limit + 1})
	if err != nil {
		return nil, 0, err
	}
	var out []api.Message
	for _, msg := range page {
		if msg.Ord > throughOrd {
			break
		}
		if len(out) >= limit {
			return out, msg.Ord, nil
		}
		out = append(out, msg)
	}
	return out, 0, nil
}
