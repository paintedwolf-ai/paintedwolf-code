package sourceledger

import (
	"context"
	"sort"
	"unicode/utf16"

	"github.com/lycaon/lycaon/pkg/api"
)

// contributionEffects names the effect that first published each
// contribution, so a line's author can be traced to its change.
func (s *Comparisons) contributionEffects(ctx context.Context, contributions []TextContribution) (map[string]string, error) {
	out := make(map[string]string, len(contributions))
	ids := make([]string, 0, len(contributions))
	for _, c := range contributions {
		ids = append(ids, c.ID)
	}
	for start := 0; start < len(ids); start += effectLookupChunk {
		rows, err := s.queries.ListEffectsForContributions(ctx, ids[start:min(start+effectLookupChunk, len(ids))])
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if _, seen := out[row.ContributionID]; !seen {
				out[row.ContributionID] = row.EffectID
			}
		}
	}
	return out, nil
}

const effectLookupChunk = 500

// A saved version can contain several authors on the same line. Character
// identities retain that authorship independently of who published the file.
func (s *Comparisons) savedTextAttribution(ctx context.Context, projectID, versionID string, fallback AttributionResult) (AttributionResult, error) {
	state, err := s.versionTextState(ctx, versionID)
	if err != nil || state == nil {
		return fallback, err
	}
	side, err := s.comparisonSide(ctx, projectID, versionID)
	if err != nil || side.Availability != api.SourceContentAvailabilityAvailable {
		return fallback, err
	}
	contributions, err := s.DocumentContributions(ctx, state.DocumentID, state.Epoch, ContributionSelection{ThroughRevision: state.Revision, Inserted: state.Spans})
	if err != nil {
		return fallback, err
	}
	labels, err := s.contributionLabels(ctx, contributions)
	if err != nil {
		return fallback, err
	}
	effects, err := s.contributionEffects(ctx, contributions)
	if err != nil {
		return fallback, err
	}
	type contributionRange struct {
		start, end uint32
		index      int
		through    uint32
	}
	byClient := map[uint32][]contributionRange{}
	metadata := make([]AttributionInterval, len(contributions))
	for i, c := range contributions {
		if c.Revision > state.Revision {
			break
		}
		metadata[i] = AttributionInterval{
			Origin: c.Origin, ActorLabel: labels[c.SessionID], PersonID: c.PersonID,
			SessionID: c.SessionID, Turn: c.Turn, ToolCallID: c.ToolCallID, JobID: c.JobID,
			TS: c.CreatedAt, EffectID: effects[c.ID],
		}
		for _, r := range c.Inserted {
			byClient[r.Client] = append(byClient[r.Client], contributionRange{start: r.Start, end: r.End, index: i})
		}
	}
	for client, entries := range byClient {
		sort.Slice(entries, func(i, j int) bool { return entries[i].start < entries[j].start })
		through := uint32(0)
		for i := range entries {
			through = max(through, entries[i].end)
			entries[i].through = through
		}
		byClient[client] = entries
	}
	text := utf16.Encode([]rune(attributionText(side.Content)))
	starts := []int{0}
	for i, ch := range text {
		if ch == '\n' {
			starts = append(starts, i+1)
		}
	}
	lineAt := func(index uint32) int { return sort.SearchInts(starts, int(index)+1) }
	result := fallback
	result.Intervals = nil
	// Runs arrive in text order; one contribution's runs on shared lines merge.
	latest := map[int]int{}
	for _, span := range state.Spans {
		spanEnd := span.Clock + span.Length
		boundaries := []uint32{span.Clock, spanEnd}
		entries := byClient[span.Client]
		first := sort.Search(len(entries), func(i int) bool { return entries[i].through > span.Clock })
		var overlaps []contributionRange
		for _, entry := range entries[first:] {
			if entry.start >= spanEnd {
				break
			}
			if entry.end <= span.Clock {
				continue
			}
			overlaps = append(overlaps, entry)
			boundaries = append(boundaries, max(span.Clock, entry.start), min(spanEnd, entry.end))
		}
		sort.Slice(boundaries, func(i, j int) bool { return boundaries[i] < boundaries[j] })
		for i := 1; i < len(boundaries); i++ {
			segStart, segStop := boundaries[i-1], boundaries[i]
			if segStart == segStop {
				continue
			}
			runIndex := span.Index + segStart - span.Clock
			runLen := segStop - segStart
			startLine, endLine := lineAt(runIndex), lineAt(runIndex+runLen-1)
			seen := map[int]bool{}
			for _, ov := range overlaps {
				if ov.start > segStart || ov.end < segStop || seen[ov.index] {
					continue
				}
				seen[ov.index] = true
				if pos, ok := latest[ov.index]; ok && startLine <= result.Intervals[pos].EndLine {
					result.Intervals[pos].EndLine = max(result.Intervals[pos].EndLine, endLine)
					continue
				}
				latest[ov.index] = len(result.Intervals)
				interval := metadata[ov.index]
				interval.StartLine, interval.EndLine = startLine, endLine
				result.Intervals = append(result.Intervals, interval)
			}
		}
	}
	return result, nil
}
