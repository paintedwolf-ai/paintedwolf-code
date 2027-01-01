package history

import (
	"context"
	"fmt"
	"math/bits"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/datamark"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/pkg/api"
)

// minShownReportRunes is what a shortened worker report always keeps.
const minShownReportRunes = 2048

// reportShortener fits worker reports that no file holds into a request.
type reportShortener struct {
	recorded func(ctx context.Context, jobID string) (bool, error)
}

// SetReportRecorded supplies whether a worker job's record holds its report.
func (m *Service) SetReportRecorded(recorded func(ctx context.Context, jobID string) (bool, error)) {
	m.reports.recorded = recorded
}

// reportParts finds the host's note and the worker's words in a report that no
// file holds. A kept report is already cut to its limit.
func reportParts(row api.Message) (note, words int, ok bool) {
	if row.WorkerSummary == nil || row.ID == "" {
		return 0, 0, false
	}
	note = slices.IndexFunc(row.ContentParts, func(part api.MessageContentPart) bool {
		return part.Origin == api.MessageOriginHost &&
			(part.Source == api.ContentSourceWorkerReportNote || part.Source == api.ContentSourceWorkerReportShortened)
	})
	words = len(row.ContentParts) - 1
	return note, words, note >= 0 && note < words
}

// reportText is the part of its report that row shows.
func reportText(row api.Message) (string, bool) {
	_, words, ok := reportParts(row)
	if !ok {
		return "", false
	}
	text, ok := datamark.Unwrap(row.ContentParts[words].Content)
	return strings.TrimRight(text, "\n"), ok
}

// firstReportLimit is the largest power of two below the longest report in rows.
// Halving from there keeps a limit from following every change of the room that
// is left. Zero means that no report can give more.
func firstReportLimit(rows []api.Message) int {
	longest := 0
	for _, row := range rows {
		if text, ok := reportText(row); ok {
			longest = max(longest, utf8.RuneCountInString(text))
		}
	}
	if longest <= minShownReportRunes {
		return 0
	}
	return 1 << (bits.Len(uint(longest-1)) - 1)
}

// fit shortens reports until rows fit, because leaving out older rows never
// removes the newest one. fitted is what the rows left before that.
func (s reportShortener) fit(ctx context.Context, cfg compaction.CompactionConfig, rows []api.Message, fitted []compaction.ContextMessage, tokens, reserve int) ([]api.Message, []compaction.ContextMessage, error) {
	for limit := firstReportLimit(rows); limit >= minShownReportRunes && compaction.EstimateMessagesTokens(fitted) > tokens; limit /= 2 {
		var err error
		if rows, err = s.shorten(ctx, rows, limit); err != nil {
			return nil, nil, err
		}
		fitted = compaction.DeterministicFitWithReserve(ctx, cfg, compaction.ContextMessagesFromAPI(rows), tokens, reserve)
	}
	return rows, fitted, nil
}

// shorten shows at most limit runes of every report.
func (s reportShortener) shorten(ctx context.Context, rows []api.Message, limit int) ([]api.Message, error) {
	return s.project(ctx, rows, func(api.Message) int { return limit })
}

// replay shows the reports as long as an earlier request showed them.
func (s reportShortener) replay(ctx context.Context, rows []api.Message, shown map[string]int) ([]api.Message, error) {
	if len(shown) == 0 {
		return rows, nil
	}
	return s.project(ctx, rows, func(row api.Message) int { return shown[row.ID] })
}

func (s reportShortener) project(ctx context.Context, rows []api.Message, limit func(api.Message) int) ([]api.Message, error) {
	out := slices.Clone(rows)
	for i, row := range out {
		text, ok := reportText(row)
		runes := limit(row)
		if !ok || runes <= 0 || utf8.RuneCountInString(text) <= runes {
			continue
		}
		shortened, err := s.shortenRow(ctx, row, text, runes)
		if err != nil {
			return nil, err
		}
		out[i] = shortened
	}
	return out, nil
}

func (s reportShortener) shortenRow(ctx context.Context, row api.Message, text string, limit int) (api.Message, error) {
	env, ok := workercompletion.ParseWorkerCompletionEnvelope(row.WorkerSummary.Envelope)
	if !ok {
		return row, nil
	}
	total := utf8.RuneCountInString(strings.TrimRight(workercompletion.FormatWorkerReportBody(env), "\n"))
	text = reportStart(text, limit)
	shown := utf8.RuneCountInString(text)
	job := row.WorkerSummary.WorkerID
	recorded := false
	if s.recorded != nil {
		var err error
		if recorded, err = s.recorded(ctx, job); err != nil {
			return row, err
		}
	}
	notice, err := guidance.RenderGuidanceWithReach(ctx, turnReach(ctx), guidance.UtilityWorkerReportShortenedRef, map[string]any{
		"chars": total, "shown_chars": shown, "left_out_chars": total - shown, "recorded": recorded, "task_id": job,
	})
	if err != nil {
		return row, fmt.Errorf("say that a worker report was shortened: %w", err)
	}
	note, words, _ := reportParts(row)
	row.ContentParts = slices.Clone(row.ContentParts)
	row.ContentParts[note].Content = notice
	row.ContentParts[note].Source = api.ContentSourceWorkerReportShortened
	row.ContentParts[words].Content = datamark.Reframe(row.ContentParts[words].Content, text)
	// The stored text is the whole envelope, and a size count reads it.
	row.Content = transcript.ProjectContentParts(row.Role, row.ContentParts)
	row.RequestAssembly.ModelProjected = false
	return row, nil
}

// reportStart is the first limit runes of text. It ends at a line unless that
// gives up more than half, as for a brief on one line. Applied to its own
// length, it returns the same start.
func reportStart(text string, limit int) string {
	end, count := 0, 0
	for end = range text {
		if count == limit {
			break
		}
		count++
	}
	if text[end] != '\n' {
		if line := strings.LastIndexByte(text[:end], '\n'); line > end/2 {
			end = line
		}
	}
	return strings.TrimRight(text[:end], "\n")
}

// shortenedReports maps each shortened report to the runes it shows.
func shortenedReports(rows []api.Message) map[string]int {
	var shown map[string]int
	for _, row := range rows {
		note, _, ok := reportParts(row)
		if !ok || row.ContentParts[note].Source != api.ContentSourceWorkerReportShortened {
			continue
		}
		if text, ok := reportText(row); ok {
			if shown == nil {
				shown = map[string]int{}
			}
			shown[row.ID] = utf8.RuneCountInString(text)
		}
	}
	return shown
}
