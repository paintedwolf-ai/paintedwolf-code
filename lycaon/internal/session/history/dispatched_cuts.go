package history

import (
	"crypto/sha256"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

func snapshotSummaries(rows []api.Message) []modelcall.HistorySummaryState {
	var out []modelcall.HistorySummaryState
	for _, row := range rows {
		if !messageview.IsCompactionSummary(row.ContentParts) || strings.TrimSpace(row.ID) == "" {
			continue
		}
		digest, _ := fittedMessageDigest(row)
		out = append(out, modelcall.HistorySummaryState{
			SourceID: "history:summary:" + strings.TrimSpace(row.ID),
			Digest:   digest,
		})
	}
	return out
}

// requestBuild carries the exact view, cutoffs, and canonical input rows from
// which one fitted request was constructed.
type requestBuild struct {
	view            *store.CompactionView
	key             cutoffKey
	authority       string
	tail            cutoffMark
	work            cutoffMark
	fit             cutoffMark
	bodies          int64
	tailDim         string
	workDim         string
	shortenedOrds   []int64
	canonicalSource []api.Message
}

// buildHistoryCutState captures the self-describing history cut state of one
// fitted request. Adjacent succeeded requests are diffed against each other in
// the prompt-cache ledger via modelcall.HistoryCutState.Transition.
func buildHistoryCutState(
	build requestBuild,
	original, fitted []api.Message,
	anchorsRebuilt bool,
) modelcall.HistoryCutState {
	notices := snapshotCoverageNotices(fitted)
	fitOmissions := newHistorySource(original, store.EarlierMessages{}, original).omitted(disjointOmissionIntervals(original, fitted))
	omissions := fittedOmissionIntervals(fitOmissions, notices)

	state := modelcall.HistoryCutState{
		Present:        true,
		AnchorsRebuilt: anchorsRebuilt,
		Key: modelcall.HistoryCutKey{
			Generation: build.key.generation,
			Provider:   build.key.provider,
			Model:      build.key.model,
			Window:     build.key.window,
			Hard:       build.key.hard,
			Target:     build.key.target,
		},
		Authority:                   build.authority,
		TailOrd:                     build.tail.ord,
		WorkingSetOrd:               build.work.ord,
		FitOrd:                      build.fit.ord,
		BodiesOrd:                   build.bodies,
		TailLimitingDimension:       build.tailDim,
		WorkingSetLimitingDimension: build.workDim,
		FitOmissions:                fitOmissions,
		Omissions:                   omissions,
		Notices:                     notices,
		Anchored:                    snapshotAnchored(fitted),
		Summaries:                   snapshotSummaries(fitted),
		ShortenedOrds:               slices.Clone(build.shortenedOrds),
		MaxCanonicalOrd:             maxCanonicalOrd(fitted),
	}
	if build.view != nil {
		state.CoveredThroughOrd = build.view.CoveredThroughOrd
		state.CoveredThroughID = build.view.CoveredThroughID
	}
	fittedOrds := make(map[int64]bool, len(fitted))
	for _, row := range fitted {
		if row.Ord > 0 {
			fittedOrds[row.Ord] = true
			state.RetainedOrds = append(state.RetainedOrds, row.Ord)
		}
	}
	source := build.canonicalSource
	if len(source) == 0 {
		source = fitted
	}
	for _, row := range source {
		if row.Ord <= 0 || !fittedOrds[row.Ord] {
			continue
		}
		dig, err := CanonicalRowDigest(row)
		if err != nil {
			continue
		}
		if state.RetainedDigests == nil {
			state.RetainedDigests = make(map[int64][sha256.Size]byte, len(fittedOrds))
		}
		state.RetainedDigests[row.Ord] = dig
		if row.Ord > state.LastRetainedOrd {
			state.LastRetainedOrd = row.Ord
		}
	}
	return state
}
