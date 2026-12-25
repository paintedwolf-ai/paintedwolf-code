package transcript

import (
	"context"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

// wholeTranscriptBatch bounds the rows held at once while a transcript is read
// from end to end.
const wholeTranscriptBatch = 100

// ReadWholeTranscript passes a chat's redacted transcript to visit in ascending
// batches that all come from one moment. Tool arguments and results are whole.
// visit runs at least once, so an empty chat still reports its watermark.
func (m *Service) ReadWholeTranscript(ctx context.Context, id string, visit func(api.SessionTranscriptPage) error) error {
	if m.reconcile != nil {
		_ = m.reconcile.ReconcileOrphanedRuns(ctx, id)
	}
	return m.transcriptStore.ReadTranscriptSnapshot(ctx, id, func(snapshot store.TranscriptSnapshot) error {
		after := int64(0)
		for {
			page, err := snapshot.Page(ctx, api.TranscriptPageQuery{Limit: wholeTranscriptBatch, After: &after})
			if err != nil {
				return err
			}
			more := page.AfterCursor != ""
			if n := len(page.Messages); n > 0 {
				after = page.Messages[n-1].Ord
			}
			if page, err = m.wholePage(ctx, snapshot, id, page); err != nil {
				return err
			}
			if err := visit(page); err != nil {
				return err
			}
			if !more {
				return nil
			}
		}
	})
}

func (m *Service) wholePage(ctx context.Context, snapshot store.TranscriptSnapshot, id string, page api.SessionTranscriptPage) (api.SessionTranscriptPage, error) {
	origins, err := snapshot.MessageOrigins(ctx, missingCallOwners(page.Messages))
	if err != nil {
		return page, err
	}
	summaries, err := snapshot.LatestWorkerSummaries(ctx, missingSummaryJobs(page.Messages))
	if err != nil {
		return page, err
	}
	receipts, err := snapshot.TurnLoadReceipts(ctx, openingMessageIDs(page.Messages))
	if err != nil {
		return page, err
	}
	loads := make([]api.TurnLoad, 0, len(receipts))
	for _, receipt := range receipts {
		loads = append(loads, TurnLoadWire(receipt))
	}
	page.TurnLoads = turnLoadsByOpening(loads)
	page.Messages = messageview.WholeTranscriptMessagesWithContext(m.Streams.StampMessages(id, page.Messages), origins, summaries)
	page.BeforeCursor, page.AfterCursor = "", ""
	return page, nil
}
