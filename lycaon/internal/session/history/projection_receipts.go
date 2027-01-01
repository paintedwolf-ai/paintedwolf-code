package history

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/requestframe"
)

// disjointOmissionIntervals computes the exact contiguous omitted canonical
// ordinal intervals between original and fitted rows, preserving disjoint gaps
// caused by pinned rows.
func disjointOmissionIntervals(original, fitted []api.Message) []modelcall.HistoryOmissionInterval {
	if len(original) == 0 {
		return nil
	}
	kept := make(map[int64]bool, len(fitted))
	for _, row := range fitted {
		if row.Ord > 0 {
			kept[row.Ord] = true
		}
	}
	var omitted []int64
	for _, row := range original {
		if row.Ord > 0 && !kept[row.Ord] {
			omitted = append(omitted, row.Ord)
		}
	}
	if len(omitted) == 0 {
		return nil
	}
	slices.Sort(omitted)
	omitted = slices.Compact(omitted)
	var intervals []modelcall.HistoryOmissionInterval
	start, prev := omitted[0], omitted[0]
	for _, ord := range omitted[1:] {
		if ord == prev+1 {
			prev = ord
			continue
		}
		intervals = append(intervals, modelcall.HistoryOmissionInterval{From: start, Through: prev})
		start, prev = ord, ord
	}
	intervals = append(intervals, modelcall.HistoryOmissionInterval{From: start, Through: prev})
	return intervals
}

func snapshotCoverageNotices(rows []api.Message) []modelcall.HistoryCoverageNoticeState {
	var out []modelcall.HistoryCoverageNoticeState
	for _, row := range rows {
		if !messageview.IsHistoryCoverageNotice(row) {
			continue
		}
		from, through, _ := coverageNoticeInterval(row)
		digest, _ := fittedMessageDigest(row)
		out = append(out, modelcall.HistoryCoverageNoticeState{
			SourceID: modelcall.MessageSourceID(modelcall.PromptSourceTierHistory, 0, row),
			From:     from,
			Through:  through,
			Digest:   digest,
		})
	}
	return out
}

func snapshotAnchored(rows []api.Message) []modelcall.HistoryAnchoredState {
	var out []modelcall.HistoryAnchoredState
	var after int64
	for _, row := range rows {
		if row.Ord > 0 {
			after = row.Ord
		}
		if role := row.RequestAssembly.Role; role != requestframe.SkillProcedure && role != requestframe.SkillPointer {
			continue
		}
		digest, _ := fittedMessageDigest(row)
		out = append(out, modelcall.HistoryAnchoredState{
			SourceID: modelcall.MessageSourceID(modelcall.PromptSourceTierHistory, 0, row),
			AfterOrd: after,
			Digest:   digest,
		})
	}
	return out
}

// fittedOmissionIntervals merges canonical intervals omitted during request
// fitting with the intervals already represented by coverage notices in the
// fitted history (such as tail or working-set cuts applied before FitRequest).
func fittedOmissionIntervals(fitOmissions []modelcall.HistoryOmissionInterval, notices []modelcall.HistoryCoverageNoticeState) []modelcall.HistoryOmissionInterval {
	raw := slices.Clone(fitOmissions)
	for _, n := range notices {
		if n.From > 0 && n.Through >= n.From {
			raw = append(raw, modelcall.HistoryOmissionInterval{From: n.From, Through: n.Through})
		}
	}
	return modelcall.MergeOmissionIntervals(raw)
}

func maxCanonicalOrd(rows []api.Message) int64 {
	var out int64
	for _, r := range rows {
		if r.Ord > out {
			out = r.Ord
		}
	}
	return out
}

// attachFittedProvenance refreshes the history entries and request-bound cut
// state on req.Provenance after FitRequest projects/trims history.
func attachFittedProvenance(
	req *modelcall.CompletionRequest,
	sessionID string,
	provenanceMessages []api.Message,
	facts modelcall.HistoryCutFacts,
	historyState modelcall.HistoryCutState,
	receipts []modelcall.PromptChangeReceipt,
) {
	if req == nil {
		return
	}
	if req.Provenance == nil && len(receipts) == 0 && len(facts.Omissions) == 0 {
		return
	}
	if req.Provenance == nil {
		req.Provenance = &modelcall.PromptProvenance{
			AgentID: strings.TrimSpace(req.Debug.AgentType),
		}
	}
	prov := req.Provenance
	prov.History = historyState
	prov.Omissions = slices.Clone(facts.Omissions)
	prov.AddReceipts(receipts...)

	// Preserve tool entries and rebuild message entries to match fitted req.Messages.
	var toolsOnly []modelcall.PromptSourceEntry
	for _, src := range prov.Sources {
		if src.Tier == modelcall.PromptSourceTierTools {
			toolsOnly = append(toolsOnly, src)
		}
	}
	messages := provenanceMessages
	if len(messages) == 0 {
		messages = req.Messages
	}
	standingEnd, historyEnd := modelcall.MessageTierBounds(messages)
	rev := fmt.Sprintf("gen:%d", facts.Generation)

	rebuilt := make([]modelcall.PromptSourceEntry, 0, len(toolsOnly)+len(messages))
	rebuilt = append(rebuilt, toolsOnly...)
	for i, msg := range messages {
		tier := modelcall.MessageTier(i, standingEnd, historyEnd)
		digest, n := fittedMessageDigest(msg)
		entry := modelcall.PromptSourceEntry{
			SourceID:        modelcall.MessageSourceID(tier, i, msg),
			Tier:            tier,
			RowKind:         modelcall.MessageRowKind(tier, msg),
			OrdFrom:         msg.Ord,
			OrdThrough:      msg.Ord,
			ContentDigest:   digest,
			ByteLen:         n,
			MessageIndex:    i,
			CacheBreakpoint: msg.PromptCacheBreakpoint,
			Inputs:          msg.RequestAssembly.Inputs,
		}
		if tier == modelcall.PromptSourceTierHistory {
			entry.Lineage = sessionID
			entry.Revision = rev
		}
		rebuilt = append(rebuilt, entry)
	}
	prov.Sources = rebuilt
}

func fittedMessageDigest(m api.Message) ([sha256.Size]byte, int) {
	payload := struct {
		Role      api.MessageRole
		Content   string
		Calls     []api.ToolCall `json:",omitempty"`
		Result    *api.ToolResult
		Artifacts []string `json:",omitempty"`
		Reasoning *api.ModelReasoning
	}{m.Role, m.Content, m.ToolCalls, m.ToolResult.AsModelReads(), m.ArtifactIDs, m.ModelReasoning}
	raw, err := json.Marshal(payload)
	if err != nil {
		return [sha256.Size]byte{}, 0
	}
	return sha256.Sum256(raw), len(raw)
}
