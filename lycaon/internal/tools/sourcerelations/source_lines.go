package sourcerelations

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/pkg/api"
)

func (b *rootBinder) readSourceLines(ctx context.Context, req recordrelations.Request) ([]recordrelations.SourceLinesRow, []recordrelations.Incomplete, error) {
	before := b.settle(ctx)
	pathFilter, _ := req.Equal["path"].(string)

	paths := []string{pathFilter}
	if pathFilter == "" {
		var err error
		if paths, err = b.cfg.History.Files.AttributedPaths(ctx, b.cfg.ProjectID, b.cfg.Branch, b.cfg.Root.ID); err != nil {
			return nil, nil, fmt.Errorf("source_lines files: %w", err)
		}
	}

	readable, err := b.cfg.Readable(ctx)
	if err != nil {
		return nil, nil, err
	}
	var rows []recordrelations.SourceLinesRow
	for _, rel := range paths {
		if !readable(rel) {
			continue
		}
		res, err := b.cfg.History.Files.QueryAttribution(ctx, b.cfg.ProjectID, b.cfg.Branch, b.cfg.Root.ID, rel)
		if isHistoryMissing(err) {
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("source_lines attribution %s: %w", rel, err)
		}
		if res.FileID == "" {
			continue
		}
		for _, iv := range res.Intervals {
			actor := string(sourceledger.ClassifyActor(iv.Origin, iv.SessionID, b.cfg.SessionID))
			var detail string
			var turn int
			if iv.Origin == api.SourceChangeOriginAgent {
				turn = iv.Turn
				if actor == string(sourceledger.ActorAgent) {
					detail = sourceledger.ActorDetail(iv.ActorLabel, iv.JobID)
				}
			}
			rows = append(rows, recordrelations.SourceLinesRow{
				RootId:    b.cfg.Root.ID,
				Path:      rel,
				StartLine: int64(iv.StartLine),
				EndLine:   int64(iv.EndLine),
				Actor:     actor,
				Detail:    optString(detail),
				Turn:      optInt64(turn),
				At:        optString(iv.TS.UTC().Format(StampTimeLayout)),
			})
		}
	}
	_, gaps := b.windowGaps(before)
	return rows, gaps, nil
}
