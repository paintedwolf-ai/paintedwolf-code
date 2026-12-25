package history

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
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

func buildDisjointOrdinalReceipts(ords []int64, reason string) []modelcall.PromptChangeReceipt {
	return buildDisjointReceiptsWithKind(ords, modelcall.ReceiptLineageChanged, reason)
}

func buildDisjointReceiptsWithKind(ords []int64, kind modelcall.PromptChangeReceiptKind, reason string) []modelcall.PromptChangeReceipt {
	if len(ords) == 0 {
		return nil
	}
	slices.Sort(ords)
	ords = slices.Compact(ords)
	var out []modelcall.PromptChangeReceipt
	start, end := ords[0], ords[0]
	for _, ord := range ords[1:] {
		if ord == end+1 {
			end = ord
			continue
		}
		out = append(out, modelcall.PromptChangeReceipt{
			Kind:       kind,
			Tier:       modelcall.PromptSourceTierHistory,
			OrdFrom:    start,
			OrdThrough: end,
			Reason:     reason,
		})
		start, end = ord, ord
	}
	out = append(out, modelcall.PromptChangeReceipt{
		Kind:       kind,
		Tier:       modelcall.PromptSourceTierHistory,
		OrdFrom:    start,
		OrdThrough: end,
		Reason:     reason,
	})
	return out
}

// coverageNoticeSnapshot captures the identity, covered interval, and digest of
// one history coverage notice present in a dispatched request.
type coverageNoticeSnapshot struct {
	sourceID string
	from     int64
	through  int64
	digest   [sha256.Size]byte
}

func snapshotCoverageNotices(rows []api.Message) []coverageNoticeSnapshot {
	var out []coverageNoticeSnapshot
	for _, row := range rows {
		if !messageview.IsHistoryCoverageNotice(row) {
			continue
		}
		from, through, _ := coverageNoticeInterval(row)
		digest, _ := fittedMessageDigest(row)
		out = append(out, coverageNoticeSnapshot{
			sourceID: "history:" + row.ID,
			from:     from,
			through:  through,
			digest:   digest,
		})
	}
	return out
}

// fittedOmissionIntervals merges canonical intervals omitted during request
// fitting with the intervals already represented by coverage notices in the
// fitted history (such as tail or working-set cuts applied before FitRequest).
func fittedOmissionIntervals(fitOmissions []modelcall.HistoryOmissionInterval, notices []coverageNoticeSnapshot) []modelcall.HistoryOmissionInterval {
	raw := slices.Clone(fitOmissions)
	for _, n := range notices {
		if n.from > 0 && n.through >= n.from {
			raw = append(raw, modelcall.HistoryOmissionInterval{From: n.from, Through: n.through})
		}
	}
	return mergeOmissionIntervals(raw)
}

// buildCutoffReceipts translates a cutoff state transition into scoped
// PromptChangeReceipts with exact affected ordinal intervals and IDs.
func buildCutoffReceipts(
	prev, cur cutoffState,
	view *store.CompactionView,
	fitOmissions []modelcall.HistoryOmissionInterval,
	curNotices []coverageNoticeSnapshot,
	fitted []api.Message,
) []modelcall.PromptChangeReceipt {
	var receipts []modelcall.PromptChangeReceipt
	rev := fmt.Sprintf("gen:%d", cur.key.generation)

	if cur.change == cutoffViewChanged && view != nil && view.CoveredThroughOrd > 0 {
		from := int64(1)
		if prev.coveredOrd > 0 && prev.coveredOrd < view.CoveredThroughOrd {
			from = prev.coveredOrd + 1
		}
		receipts = append(receipts, modelcall.PromptChangeReceipt{
			Kind:       modelcall.ReceiptSummaryPublished,
			Tier:       modelcall.PromptSourceTierHistory,
			OrdFrom:    from,
			OrdThrough: view.CoveredThroughOrd,
			Reason:     cutoffViewChanged,
			Revision:   rev,
		})
		for _, row := range fitted {
			if messageview.IsCompactionSummary(row.ContentParts) && row.ID != "" {
				receipts = append(receipts, modelcall.PromptChangeReceipt{
					Kind:     modelcall.ReceiptSummaryPublished,
					Tier:     modelcall.PromptSourceTierHistory,
					SourceID: "history:summary:" + row.ID,
					Reason:   cutoffViewChanged,
					Revision: rev,
				})
			}
		}
	}

	if cur.bodies > prev.bodies {
		from := prev.bodies + 1
		if from < 1 {
			from = 1
		}
		receipts = append(receipts, modelcall.PromptChangeReceipt{
			Kind:       modelcall.ReceiptToolBodyProjected,
			Tier:       modelcall.PromptSourceTierHistory,
			OrdFrom:    from,
			OrdThrough: cur.bodies,
			Reason:     cutoffFitAdvanced,
			Revision:   rev,
		})
	}

	if cur.fit.ord > prev.fit.ord {
		from := max(int64(1), prev.fit.ord)
		through := cur.fit.ord - 1
		if through >= from {
			receipts = append(receipts, modelcall.PromptChangeReceipt{
				Kind:       modelcall.ReceiptFitCutoffAdvanced,
				Tier:       modelcall.PromptSourceTierHistory,
				OrdFrom:    from,
				OrdThrough: through,
				Reason:     cutoffFitAdvanced,
				Revision:   rev,
			})
		}
	}

	if cur.work.ord > prev.work.ord {
		from := max(int64(1), prev.work.ord)
		through := cur.work.ord - 1
		if through >= from {
			receipts = append(receipts, modelcall.PromptChangeReceipt{
				Kind:       modelcall.ReceiptWorkingSetAdvanced,
				Tier:       modelcall.PromptSourceTierHistory,
				OrdFrom:    from,
				OrdThrough: through,
				Reason:     cutoffWorkAdvanced,
				Revision:   rev,
			})
		}
	}

	if cur.tail.ord > prev.tail.ord {
		from := max(int64(1), prev.tail.ord)
		through := cur.tail.ord - 1
		if through >= from {
			receipts = append(receipts, modelcall.PromptChangeReceipt{
				Kind:       modelcall.ReceiptTailCutoffAdvanced,
				Tier:       modelcall.PromptSourceTierHistory,
				OrdFrom:    from,
				OrdThrough: through,
				Reason:     cutoffTailAdvanced,
				Revision:   rev,
			})
		}
	}

	receipts = appendCoverageNoticeReceipts(receipts, prev.notices, curNotices, fitOmissions, cur.change, rev)

	if cur.change == cutoffLineageChanged || cur.change == cutoffConfigChanged || cur.change == cutoffRebuilt {
		kind := modelcall.ReceiptStateRebuilt
		switch cur.change {
		case cutoffLineageChanged:
			kind = modelcall.ReceiptLineageChanged
		case cutoffConfigChanged:
			kind = modelcall.ReceiptConfigChanged
		}
		if maxOrd := maxCanonicalOrd(fitted); maxOrd > 0 {
			receipts = append(receipts, modelcall.PromptChangeReceipt{
				Kind:       kind,
				Tier:       modelcall.PromptSourceTierHistory,
				OrdFrom:    1,
				OrdThrough: maxOrd,
				Reason:     cur.change,
				Revision:   rev,
			})
		}
	}

	return receipts
}

// appendCoverageNoticeReceipts emits scoped omission receipts for coverage
// notices that newly appeared, changed interval or digest, or disappeared,
// plus any canonical intervals dropped during request fitting.
func appendCoverageNoticeReceipts(
	receipts []modelcall.PromptChangeReceipt,
	prev, cur []coverageNoticeSnapshot,
	fitOmissions []modelcall.HistoryOmissionInterval,
	change, rev string,
) []modelcall.PromptChangeReceipt {
	reason := change
	if reason == "" {
		reason = "omission_changed"
	}
	prevByID := make(map[string]coverageNoticeSnapshot, len(prev))
	for _, n := range prev {
		prevByID[n.sourceID] = n
	}
	curByID := make(map[string]coverageNoticeSnapshot, len(cur))
	changedIntervals := slices.Clone(fitOmissions)
	var changedNoticeIDs []string
	for _, n := range cur {
		curByID[n.sourceID] = n
		if prior, existed := prevByID[n.sourceID]; !existed || prior != n {
			changedNoticeIDs = append(changedNoticeIDs, n.sourceID)
			if n.from > 0 && n.through >= n.from {
				changedIntervals = append(changedIntervals, modelcall.HistoryOmissionInterval{From: n.from, Through: n.through})
			}
		}
	}
	for _, p := range prev {
		if _, stillPresent := curByID[p.sourceID]; !stillPresent {
			changedNoticeIDs = append(changedNoticeIDs, p.sourceID)
		}
	}
	for _, iv := range mergeOmissionIntervals(changedIntervals) {
		receipts = append(receipts, modelcall.PromptChangeReceipt{
			Kind:       modelcall.ReceiptOmissionInterval,
			Tier:       modelcall.PromptSourceTierHistory,
			OrdFrom:    iv.From,
			OrdThrough: iv.Through,
			Reason:     reason,
			Revision:   rev,
		})
	}
	for _, sid := range changedNoticeIDs {
		receipts = append(receipts, modelcall.PromptChangeReceipt{
			Kind:     modelcall.ReceiptOmissionInterval,
			Tier:     modelcall.PromptSourceTierHistory,
			SourceID: sid,
			Reason:   reason,
			Revision: rev,
		})
	}
	return receipts
}

// mergeContinuityReceipts combines cutoff receipts with scoped continuity
// receipts from ValidateHistoryContinuityFromSnapshot without letting a
// generic state_rebuilt cutoff reset widen disjoint or covered-only receipts
// into a full-history waiver.
func mergeContinuityReceipts(
	cutoffReceipts []modelcall.PromptChangeReceipt,
	continuityReceipts []modelcall.PromptChangeReceipt,
	generation int,
) []modelcall.PromptChangeReceipt {
	if len(continuityReceipts) == 0 {
		return cutoffReceipts
	}
	rev := fmt.Sprintf("gen:%d", generation)
	out := make([]modelcall.PromptChangeReceipt, 0, len(cutoffReceipts)+len(continuityReceipts))
	for _, r := range cutoffReceipts {
		if r.Kind == modelcall.ReceiptStateRebuilt && r.Reason == cutoffRebuilt {
			continue
		}
		out = append(out, r)
	}
	for _, r := range continuityReceipts {
		if r.Revision == "" {
			r.Revision = rev
		}
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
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

// attachFittedProvenance refreshes the history entries on req.Provenance after
// FitRequest projects/trims history and appends scoped projection receipts.
func attachFittedProvenance(
	req *modelcall.CompletionRequest,
	sessionID string,
	facts modelcall.HistoryCutFacts,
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
	prov.Omissions = slices.Clone(facts.Omissions)
	prov.AddReceipts(receipts...)

	// Preserve tool entries and rebuild message entries to match fitted req.Messages.
	var toolsOnly []modelcall.PromptSourceEntry
	for _, src := range prov.Sources {
		if src.Tier == modelcall.PromptSourceTierTools {
			toolsOnly = append(toolsOnly, src)
		}
	}
	standingEnd, historyEnd := fittedTierBounds(req.Messages)
	rev := fmt.Sprintf("gen:%d", facts.Generation)
	lineage := fmt.Sprintf("%s:gen:%d:cov:%d", sessionID, facts.Generation, facts.CoveredThroughOrd)

	rebuilt := make([]modelcall.PromptSourceEntry, 0, len(toolsOnly)+len(req.Messages))
	rebuilt = append(rebuilt, toolsOnly...)
	for i, msg := range req.Messages {
		tier := modelcall.PromptSourceTierTail
		if i < standingEnd {
			tier = modelcall.PromptSourceTierStanding
		} else if i < historyEnd {
			tier = modelcall.PromptSourceTierHistory
		}
		digest, n := fittedMessageDigest(msg)
		rebuilt = append(rebuilt, modelcall.PromptSourceEntry{
			SourceID:        fittedSourceID(tier, i, msg),
			Tier:            tier,
			RowKind:         fittedRowKind(tier, msg),
			OrdFrom:         msg.Ord,
			OrdThrough:      msg.Ord,
			Lineage:         lineage,
			Revision:        rev,
			ContentDigest:   digest,
			ByteLen:         n,
			MessageIndex:    i,
			CacheBreakpoint: msg.PromptCacheBreakpoint,
		})
	}
	prov.Sources = rebuilt
}

func fittedTierBounds(messages []api.Message) (standingEnd, historyEnd int) {
	standingEnd = len(messages)
	for i, m := range messages {
		if m.Role != api.MessageRoleSystem || (m.Origin == api.MessageOriginHost && m.Visibility == api.MessageVisibilityInternal && m.Kind != "") {
			standingEnd = i
			break
		}
		if m.PromptCacheBreakpoint == api.PromptCacheTierStanding {
			standingEnd = i + 1
			break
		}
	}
	markedStanding := false
	for i, m := range messages {
		switch m.PromptCacheBreakpoint {
		case api.PromptCacheTierNone:
		case api.PromptCacheTierStanding:
			standingEnd = i + 1
			markedStanding = true
		case api.PromptCacheTierHistory:
			historyEnd = i + 1
		}
	}
	if !markedStanding && historyEnd == 0 {
		historyEnd = len(messages)
	}
	if historyEnd < standingEnd {
		historyEnd = standingEnd
	}
	return standingEnd, historyEnd
}

func fittedSourceID(tier modelcall.PromptSourceTier, idx int, msg api.Message) string {
	if id := strings.TrimSpace(msg.ID); id != "" {
		if messageview.IsCompactionSummary(msg.ContentParts) {
			return "history:summary:" + id
		}
		return fmt.Sprintf("%s:%s", tier, id)
	}
	if kind := strings.TrimSpace(string(msg.Kind)); kind != "" {
		return fmt.Sprintf("%s:%s:%d", tier, kind, idx)
	}
	if tier == modelcall.PromptSourceTierStanding && idx == 0 {
		return "standing:system_prompt"
	}
	if msg.Ord > 0 {
		return fmt.Sprintf("%s:ord:%d", tier, msg.Ord)
	}
	return fmt.Sprintf("%s:%s:%d", tier, msg.Role, idx)
}

func fittedRowKind(tier modelcall.PromptSourceTier, msg api.Message) string {
	if messageview.IsCompactionSummary(msg.ContentParts) {
		return "compaction_summary"
	}
	if messageview.IsHistoryCoverageNotice(msg) {
		return "omission_notice"
	}
	if kind := strings.TrimSpace(string(msg.Kind)); kind != "" {
		return kind
	}
	if tier == modelcall.PromptSourceTierStanding {
		return "standing_system"
	}
	if tier == modelcall.PromptSourceTierTail {
		return "tail_inject"
	}
	return string(msg.Role)
}

func fittedMessageDigest(m api.Message) ([sha256.Size]byte, int) {
	payload := struct {
		Role      api.MessageRole
		Content   string
		Calls     []api.ToolCall
		Result    *api.ToolResult
		Artifacts []string
		Reasoning *api.ModelReasoning
	}{m.Role, m.Content, m.ToolCalls, m.ToolResult.AsModelReads(), m.ArtifactIDs, m.ModelReasoning}
	raw, err := json.Marshal(payload)
	if err != nil {
		return [sha256.Size]byte{}, 0
	}
	return sha256.Sum256(raw), len(raw)
}
