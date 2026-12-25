package history

import (
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/pkg/api"
)

func isCompactionSummaryOrCheckpoint(row api.Message) bool {
	return row.CompactionCheckpoint || messageview.IsCompactionSummary(row.ContentParts)
}

func isCompactionHeadRow(row api.Message, viewByID map[string]api.Message) bool {
	if isCompactionSummaryOrCheckpoint(row) {
		return true
	}
	if row.Ord <= 0 {
		if viewMsg, ok := viewByID[row.ID]; ok && viewMsg.Ord <= 0 {
			return true
		}
	}
	return false
}

func isProjectedHistoryMetadata(row api.Message) bool {
	return isCompactionSummaryOrCheckpoint(row) ||
		row.RequestAssembly.Role.Properties().Metadata ||
		messageview.IsHistoryCoverageNotice(row) ||
		row.ID == "host-context-trim-notice" ||
		row.ID == "host-skill-procedure" ||
		row.ID == "host-skill-pointer"
}

type interleavedFrameRow struct {
	row      api.Message
	anchorID string
	afterIDs map[string]bool
}

// requestProjection separates canonical history from the live request frame.
type requestProjection struct {
	messages    []api.Message
	history     []api.Message
	frame       []api.Message
	prefixFrame []api.Message
	interleaved []interleavedFrameRow
	suffixFrame []api.Message
}

func projectRequest(messages, history []api.Message) requestProjection {
	p := requestProjection{messages: messages}
	ids := make(map[string]bool, len(history))
	for _, row := range history {
		if row.ID != "" {
			ids[row.ID] = true
		}
	}
	belongsToHistory := func(row api.Message) bool {
		if row.RequestAssembly.Role != "" {
			return row.RequestAssembly.Role.Properties().ProjectedHistory
		}
		return ids[row.ID] || isCompactionSummaryOrCheckpoint(row)
	}
	firstHistIdx, lastHistIdx := -1, -1
	for i, row := range messages {
		if belongsToHistory(row) {
			if firstHistIdx < 0 {
				firstHistIdx = i
			}
			lastHistIdx = i
			p.history = append(p.history, row)
		} else {
			p.frame = append(p.frame, row)
		}
	}
	if firstHistIdx < 0 {
		p.prefixFrame = append(p.prefixFrame, p.frame...)
		return p
	}
	for i := 0; i <= lastHistIdx; i++ {
		row := messages[i]
		if belongsToHistory(row) {
			continue
		}
		anchorID, anchored := hostmarker.PromptBlockAnchor(row.ID)
		if i < firstHistIdx && !anchored {
			p.prefixFrame = append(p.prefixFrame, row)
			continue
		}
		after := make(map[string]bool)
		for j := i + 1; j <= lastHistIdx; j++ {
			if belongsToHistory(messages[j]) && messages[j].ID != "" {
				if anchorID == "" {
					anchorID = messages[j].ID
				}
				after[messages[j].ID] = true
			}
		}
		p.interleaved = append(p.interleaved, interleavedFrameRow{
			row:      row,
			anchorID: anchorID,
			afterIDs: after,
		})
	}
	p.suffixFrame = append(p.suffixFrame, messages[lastHistIdx+1:]...)
	return p
}

// replace keeps frame rows in their original order and restores fitted history inside the history slot.
func (p requestProjection) replace(history []api.Message) []api.Message {
	out := make([]api.Message, 0, len(p.frame)+len(history))
	out = append(out, p.prefixFrame...)
	if len(p.interleaved) == 0 {
		out = append(out, history...)
		return append(out, p.suffixFrame...)
	}
	present := make(map[string]bool, len(history))
	for _, row := range history {
		if row.ID != "" {
			present[row.ID] = true
		}
	}
	emitted := make([]bool, len(p.interleaved))
	for _, row := range history {
		for idx, item := range p.interleaved {
			if emitted[idx] {
				continue
			}
			if item.anchorID != "" && present[item.anchorID] {
				if row.ID == item.anchorID {
					out = append(out, item.row)
					emitted[idx] = true
				}
				continue
			}
			if item.afterIDs[row.ID] {
				out = append(out, item.row)
				emitted[idx] = true
			}
		}
		out = append(out, row)
	}
	for idx, item := range p.interleaved {
		if !emitted[idx] {
			out = append(out, item.row)
		}
	}
	return append(out, p.suffixFrame...)
}
