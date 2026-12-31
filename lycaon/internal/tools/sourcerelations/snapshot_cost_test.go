package sourcerelations

import (
	"context"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/tools"
)

type SnapshotReads struct {
	Texts, Lookups, Attributions int
}

type countedHistory struct {
	tools.SourceFileHistory
	reads *SnapshotReads
}

func (h countedHistory) ReadRestorableVersion(ctx context.Context, projectID, id string) (sourceledger.RestorableVersion, error) {
	h.reads.Texts++
	return h.SourceFileHistory.ReadRestorableVersion(ctx, projectID, id)
}

func (h countedHistory) StoredVersions(ctx context.Context, projectID string, ids []string) (map[string]sourceledger.StoredVersion, error) {
	h.reads.Lookups++
	return h.SourceFileHistory.StoredVersions(ctx, projectID, ids)
}

func (h countedHistory) QueryAttribution(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (sourceledger.AttributionResult, error) {
	h.reads.Attributions++
	return h.SourceFileHistory.QueryAttribution(ctx, projectID, branch, rootID, path)
}

// Readers counts calls on the snapshot itself. Opening a view replaces
// the ledger's Files service, so a counter on the original would see none.
func (c *SnapshotReads) Readers(cfg RootConfig) *recordrelations.Readers {
	b := &rootBinder{cfg: cfg}
	count := func(view *rootBinder) {
		view.cfg.History.Files = countedHistory{SourceFileHistory: view.cfg.History.Files, reads: c}
	}
	return &recordrelations.Readers{
		SourceChanges: func(ctx context.Context, req recordrelations.Request) ([]recordrelations.SourceChangesRow, []recordrelations.Incomplete, error) {
			return readWithWindowGaps(ctx, b, func(view *rootBinder) ([]recordrelations.SourceChangesRow, []recordrelations.Incomplete, error) {
				count(view)
				snap, err := view.readSourceChangesSnapshot(ctx, req, nil)
				return snap.Rows, snap.Gaps, err
			}, nil)
		},
		SourceLines: func(ctx context.Context, req recordrelations.Request) ([]recordrelations.SourceLinesRow, []recordrelations.Incomplete, error) {
			return readWithWindowGaps(ctx, b, func(view *rootBinder) ([]recordrelations.SourceLinesRow, []recordrelations.Incomplete, error) {
				count(view)
				return view.lineRows(ctx, req)
			}, nil)
		},
	}
}
