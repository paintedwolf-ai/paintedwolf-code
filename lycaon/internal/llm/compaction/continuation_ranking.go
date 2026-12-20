package compaction

import (
	"context"
	"sort"

	"github.com/lycaon/lycaon/internal/messageview"
)

func continuationSourceLess(a, b messageview.ContinuationSource) bool {
	if a.Ord != b.Ord {
		return a.Ord < b.Ord
	}
	return a.MessageID < b.MessageID
}

func mergeAllContinuationSources(prior *messageview.Continuation, current []messageview.ContinuationSource) []messageview.ContinuationSource {
	byID := make(map[string]messageview.ContinuationSource)
	if prior != nil {
		for _, row := range prior.Sources {
			byID[row.MessageID] = row
		}
	}
	for _, row := range current {
		byID[row.MessageID] = row
	}
	rows := make([]messageview.ContinuationSource, 0, len(byID))
	for _, row := range byID {
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return continuationSourceLess(rows[i], rows[j]) })
	return rows
}

func capContinuationSources(rows []messageview.ContinuationSource, maxSources int) []messageview.ContinuationSource {
	if maxSources <= 0 {
		maxSources = defaultMaxContinuationSources
	}
	if len(rows) <= maxSources {
		return rows
	}
	selected := make(map[string]bool)
	var out []messageview.ContinuationSource
	recordedCap := min(maxRecordedDetails, maxSources)
	for _, row := range rows {
		if row.HasRecordedDetail() {
			selected[row.MessageID] = true
			out = append(out, row)
			if len(out) == recordedCap {
				break
			}
		}
	}
	for _, allowRecall := range []bool{false, true} {
		for i := len(rows) - 1; i >= 0 && len(out) < maxSources/2; i-- {
			row := rows[i]
			if (len(row.Handles) > 0 || row.Tool != "") && (row.Tool == "recall") == allowRecall && !selected[row.MessageID] {
				selected[row.MessageID] = true
				out = append(out, row)
			}
		}
	}
	// Retain oldest unsummarized references ahead of already-summarized plain
	// rows so bounded retention does not drop gaps waiting for synthesis.
	for _, row := range rows {
		if len(out) >= maxSources {
			break
		}
		if row.NeedsSynthesis() && !selected[row.MessageID] {
			selected[row.MessageID] = true
			out = append(out, row)
		}
	}
	for i := len(rows) - 1; i >= 0 && len(out) < maxSources; i-- {
		if !selected[rows[i].MessageID] {
			out = append(out, rows[i])
		}
	}
	sort.Slice(out, func(i, j int) bool { return continuationSourceLess(out[i], out[j]) })
	return out
}

func mergeContinuationSources(prior *messageview.Continuation, current []messageview.ContinuationSource, maxSources int) []messageview.ContinuationSource {
	return capContinuationSources(mergeAllContinuationSources(prior, current), maxSources)
}

// omittedUnsummarizedOrd returns the lowest canonical Ord among unsummarized
// sources in allSources that were dropped by bounded retention, or 0 if none.
func omittedUnsummarizedOrd(allSources, retained []messageview.ContinuationSource) int64 {
	kept := make(map[string]bool, len(retained))
	for _, row := range retained {
		kept[row.MessageID] = true
	}
	var minOrd int64
	for _, row := range allSources {
		if row.NeedsSynthesis() && !kept[row.MessageID] && row.Ord > 0 {
			if minOrd == 0 || row.Ord < minOrd {
				minOrd = row.Ord
			}
		}
	}
	return minOrd
}

func minPositiveOrd(a, b int64) int64 {
	if a <= 0 {
		return b
	}
	if b <= 0 || a < b {
		return a
	}
	return b
}

// ContinuationRanker orders eligible references; coverage and retention remain host-owned.
type ContinuationRanker interface {
	RankContinuation(context.Context, SessionInfo, []messageview.ContinuationSource) ([]string, error)
}

// WithContinuationRanker installs optional detail ranking without changing the baseline.
func (c *SimpleCompactor) WithContinuationRanker(ranker ContinuationRanker) *SimpleCompactor {
	out := c.WithConfig(c.cfg)
	out.ranker = ranker
	return out
}

func (c *SimpleCompactor) rankContinuation(ctx context.Context, info SessionInfo, record *messageview.Continuation) {
	if c.ranker == nil || len(record.Sources) < 2 {
		return
	}
	sources := append([]messageview.ContinuationSource(nil), record.Sources...)
	for i := range sources {
		sources[i].Handles = append([]string(nil), sources[i].Handles...)
	}
	ids, err := c.ranker.RankContinuation(ctx, info, sources)
	if err != nil || len(ids) != len(record.Sources) {
		return
	}
	byID := make(map[string]messageview.ContinuationSource, len(record.Sources))
	for _, source := range record.Sources {
		byID[source.MessageID] = source
	}
	ranked := make([]messageview.ContinuationSource, 0, len(ids))
	for _, id := range ids {
		source, ok := byID[id]
		if !ok {
			return
		}
		ranked = append(ranked, source)
		delete(byID, id)
	}
	// Rendering takes the trailing references, so highest priority belongs last.
	record.Sources = ranked
}
