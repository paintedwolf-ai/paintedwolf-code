package history

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptassembly"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

// ForceCompact publishes deterministic reductions and schedules optional synthesis.
func (m *Service) ForceCompact(ctx context.Context, sessionID string) (report compaction.CompactionReport, err error) {
	if m == nil || m.Gate == nil || m.Runner == nil {
		return report, fmt.Errorf("history service admission not configured")
	}
	turn, err := m.Gate.Capture(ctx, sessionID)
	if err != nil {
		return report, err
	}
	err = m.Runner.Execute(ctx, sessionID, func(runCtx context.Context) error {
		// Register cancellation before releasing stop admission.
		if err := m.Gate.WithSessionTreeAdmission(runCtx, sessionID, func() error {
			if !m.Gate.MayDrain(turn) {
				return lifecycle.ErrStopping
			}
			return nil
		}); err != nil {
			return err
		}
		var compactErr error
		report, compactErr = m.forceCompact(runCtx, sessionID)
		return compactErr
	})
	return report, err
}

func (m *Service) forceCompact(ctx context.Context, sessionID string) (compaction.CompactionReport, error) {
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil {
		return compaction.CompactionReport{}, err
	}
	ctx, err = m.Workspace.WithOverlays(ctx, sess)
	if err != nil {
		return compaction.CompactionReport{}, err
	}
	reader := compactionReader{transcript: m.transcriptStore, compaction: m.compactionStore}
	cfg, err := m.compactionConfig(ctx, sess)
	if err != nil {
		return compaction.CompactionReport{}, err
	}
	originals, coveredThroughOrd, coveredThroughID, sourceSeq, _, err := reader.loadPage(ctx, sess, cfg, true)
	if err != nil {
		return compaction.CompactionReport{}, err
	}
	if m.Compactor == nil {
		return compaction.CompactionReport{TokensBefore: compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(api.DropDerivedMidTurnNotes(originals)))}, fmt.Errorf("compactor not configured")
	}
	priorView, priorPending, priorOK, err := reader.currentView(ctx, sess)
	if err != nil {
		return compaction.CompactionReport{}, err
	}
	if len(originals) == 0 {
		return compaction.CompactionReport{CompactionGeneration: sess.CompactionGeneration}, nil
	}
	base := api.DropDerivedMidTurnNotes(api.FilterPromptHistory(promptassembly.MarkContextPins(sess, originals, min(8192, max(256, cfg.HardCeilingTokens/5)))))
	ctxMsgs := compaction.ContextMessagesFromAPI(base)
	info, err := m.sessionInfo(ctx, sess, originals)
	if err != nil {
		return compaction.CompactionReport{}, err
	}
	if priorOK {
		info.PriorContinuation = effectivePriorContinuation(priorView, priorPending)
	}
	compactor := m.Compactor
	var synth *compaction.SimpleCompactor
	if sc, ok := compactor.(*compaction.SimpleCompactor); ok {
		synth = sc.WithConfig(cfg)
		compactor = synth.Baseline()
	}
	baselineInfo := info
	if synth != nil {
		baselineInfo.Attempts = nil
	}
	var attempt attemptPass
	if synth != nil {
		attempt = m.attemptControl().explicit(ctx, sess, synth)
	}
	compact, report, err := compactor.Compact(ctx, baselineInfo, ctxMsgs, cfg.TargetTokens)
	report.CompactionGeneration = sess.CompactionGeneration
	if err != nil {
		return report, err
	}
	if !report.SessionCompacted && report.ChunksCompacted == 0 {
		if synth != nil {
			m.reductionSynthesis().scheduleProjection(ctx, synth, info, originals, ctxMsgs, report, store.CompactionView{Generation: sess.CompactionGeneration,
				CoveredThroughOrd: coveredThroughOrd, CoveredThroughID: coveredThroughID, SourceSeq: sourceSeq}, attempt)
		}
		return report, nil
	}
	if err := m.writeCompactionView(ctx, sess, originals, compact, report, coveredThroughOrd, coveredThroughID, sourceSeq); err != nil {
		return report, err
	}
	report.CompactionGeneration = sess.CompactionGeneration + 1
	if synth != nil {
		m.reductionSynthesis().scheduleProjection(ctx, synth, info, originals, compact, report, store.CompactionView{Generation: report.CompactionGeneration, Continuation: report.Continuation,
			CoveredThroughOrd: coveredThroughOrd, CoveredThroughID: coveredThroughID, SourceSeq: sourceSeq}, attempt)
	}
	return report, nil
}
