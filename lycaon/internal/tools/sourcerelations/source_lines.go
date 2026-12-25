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
		if paths, err = b.cfg.History.Files.PresentFiles(ctx, b.cfg.ProjectID, b.cfg.Branch, b.cfg.Root.ID); err != nil {
			return nil, nil, fmt.Errorf("source_lines files: %w", err)
		}
	}

	readable, err := b.cfg.Readable(ctx)
	if err != nil {
		return nil, nil, err
	}
	_, gaps := b.windowGaps(before)
	var rows []recordrelations.SourceLinesRow
	hidden := false
	for _, rel := range paths {
		if !readable(rel) {
			hidden = true
			continue
		}
		res, err := b.cfg.History.Files.QueryAttribution(ctx, b.cfg.ProjectID, b.cfg.Branch, b.cfg.Root.ID, rel)
		if err != nil && !isHistoryMissing(err) {
			return nil, nil, fmt.Errorf("source_lines attribution %s: %w", rel, err)
		}
		if err != nil || res.FileID == "" {
			unrecordedPath, err := b.pathGap(ctx, rel)
			if err != nil {
				return nil, nil, err
			}
			gaps = append(gaps, unrecordedPath...)
			continue
		}
		count, known, err := b.lineCount(ctx, res.VersionID)
		if err != nil {
			return nil, nil, fmt.Errorf("source_lines text %s: %w", rel, err)
		}
		if !known {
			gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonLedgerUnavailable, Subject: rel, Count: 1})
		}
		next := 1
		for _, iv := range res.Intervals {
			rows = b.appendUnknownLines(rows, rel, next, iv.StartLine-1)
			next = max(next, iv.EndLine+1)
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
		rows = b.appendUnknownLines(rows, rel, next, count)
	}
	if hidden {
		gaps = append(gaps, b.withheld())
	}
	return rows, gaps, nil
}

// appendUnknownLines adds the lines from first to last, whose author the
// history does not hold: they were there before it began, or a change from
// outside the app replaced the file.
func (b *rootBinder) appendUnknownLines(rows []recordrelations.SourceLinesRow, rel string, first, last int) []recordrelations.SourceLinesRow {
	if last < first {
		return rows
	}
	return append(rows, recordrelations.SourceLinesRow{
		RootId: b.cfg.Root.ID, Path: rel, StartLine: int64(first), EndLine: int64(last), Actor: string(sourceledger.ActorUnknown),
	})
}

// lineCount counts the lines of a version. A binary file has none; false means
// that the version's bytes are not kept.
func (b *rootBinder) lineCount(ctx context.Context, versionID string) (int, bool, error) {
	version, err := b.cfg.History.Files.ReadRestorableVersion(ctx, b.cfg.ProjectID, versionID)
	if isHistoryMissing(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	text, _ := version.Text()
	return len(diffLines(text)), true, nil
}
