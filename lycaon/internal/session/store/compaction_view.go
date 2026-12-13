package store

import (
	"context"
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/messageview"

	"github.com/lycaon/lycaon/pkg/api"
)

var errCompactionSourceChanged = errors.New("compaction source changed")

// CompactionView stores compacted history and its immutable ordinal watermark.
// SourceSeq detects changes to covered rows.
type CompactionView struct {
	Continuation      *messageview.Continuation
	Generation        int
	Messages          []api.Message
	CoveredThroughOrd int64
	CoveredThroughID  string
	SourceSeq         int64
	TokensBefore      int
	TokensAfter       int
	CreatedAt         time.Time
}

// HistorySnapshot captures one read-transaction snapshot of the session's
// transcript sequence clock, active compaction view, its covered-watermark
// validity at that sequence, the bounded canonical tail rows, and any
// out-of-tail references (covered boundary, current user intent opener, and
// retained view survivor rows) resolved in the same transaction.
type HistorySnapshot struct {
	TranscriptSeq    int64
	View             *CompactionView
	ViewCurrent      bool
	Canonical        []api.Message
	Truncated        bool
	BoundaryRow      *api.Message
	CurrentIntentRow *api.Message
	ViewSurvivorRows map[string]api.Message
}

// HistorySnapshotReader reads one consistent bounded history snapshot for a session.
type HistorySnapshotReader interface {
	ReadHistorySnapshot(ctx context.Context, sessionID string, maxRows int) (HistorySnapshot, error)
}
