package pythondocuments

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

type liveStagingState struct {
	step              plannedStep
	baseRev           DocumentRevision
	committed         DocumentRevision
	bytesWritten      int64
	parentOpID        string
	firstRealReplaced bool
}

type survivingMutation struct {
	key              CanonicalKey
	seq              uint64
	op               string // a pythonruntime workspace operation or "set_times"
	target           pythonruntime.CanonicalTarget
	source           *pythonruntime.CanonicalTarget
	timesOrigin      *pythonruntime.CanonicalTarget
	data             []byte
	hasModifiedBytes bool
	replaceMode      bool
	mode             fs.FileMode
	isDir            bool
	afterChild       *int64
	accessTime       *time.Time
	modifyTime       *time.Time
	parentOpID       string
	writeOriginFrame *pythonruntime.DeclaredFrame
	flushCloseFrame  *pythonruntime.DeclaredFrame
}

// Settle publishes surviving net workspace mutations according to a single plan
// built from the final overlay state when cleanCompletion is true, or discards
// all unpublished overlay mutations with zero host publication calls when
// cleanCompletion is false.
func (a *OverlayAdapter) Settle(ctx context.Context, cleanCompletion bool) (*pythonruntime.SettlementReport, error) {
	if !cleanCompletion {
		a.mu.Lock()
		report := &pythonruntime.SettlementReport{
			CleanCompletion: false,
			Discarded:       collectDiscardedTargetsLocked(a),
		}
		clear(a.overlay)
		clear(a.diskRemovals)
		a.mu.Unlock()
		return report, nil
	}

	report := &pythonruntime.SettlementReport{
		CleanCompletion: true,
	}
	if a.store == nil {
		a.mu.Lock()
		clear(a.overlay)
		clear(a.diskRemovals)
		a.mu.Unlock()
		return report, nil
	}

	st := captureOverlayEndState(a)
	plan, preChecks, err := buildSettlementPlan(ctx, st, a.pins, a.store, a.canonicalKey)
	if err != nil {
		report.CleanCompletion = false
		report.PartialFailure = err
		report.PartialFailureError = err.Error()
		return report, err
	}
	if len(plan) == 0 {
		a.mu.Lock()
		clear(a.overlay)
		clear(a.diskRemovals)
		a.mu.Unlock()
		return report, nil
	}

	if err := verifyPlanPreChecks(ctx, a.store, preChecks, report); err != nil {
		return report, err
	}

	mutations := make([]survivingMutation, len(plan))
	for i := range plan {
		mutations[i] = plan[i].survivingMutation
	}
	directories := trackDirectoryTimes(a.store, a.pins, mutations)
	committedRevs := make([]DocumentRevision, len(plan))
	settleParentOpID := pythonruntime.ParentOperationID(ctx)
	var activeStaging *liveStagingState

	for i := range plan {
		step := plan[i]
		m := mutations[i]
		targetBase := step.targetBase
		if step.targetBaseFromStep >= 0 {
			targetBase = committedRevs[step.targetBaseFromStep]
		}
		sourceBase := step.sourceBase
		if step.sourceBaseFromStep >= 0 {
			sourceBase = committedRevs[step.sourceBaseFromStep]
		}
		if m.afterChild != nil {
			targetBase.ModTimeUnixNano = *m.afterChild
		}

		parents := directories.pendingParents(ctx, m)
		res, baseRev, err := a.publishPlannedStep(ctx, step, targetBase, sourceBase)
		parentOpID := settleParentOpID
		if parentOpID == "" {
			parentOpID = m.parentOpID
		}
		if err != nil {
			if activeStaging != nil && res.Outcome == PublishOutcomeChanged &&
				((step.internalStaging && step.stagingFor == nil && activeStaging.step.key == step.key) ||
					(m.op == pythonruntime.WorkspaceMove && m.source != nil && CanonicalKeyOf(*m.source) == activeStaging.step.key)) {
				activeStaging = nil
			} else if !step.internalStaging && activeStaging != nil && res.Outcome != PublishOutcomeNotChanged {
				activeStaging.firstRealReplaced = true
			}
			activeStaging = rollbackUnusedStaging(ctx, a.store, activeStaging)
			err = recordSettleStepFailure(a, report, activeStaging, step, res, baseRev, parentOpID, err)
			return report, err
		}

		directories.childCommitted(ctx, parents)
		committed := res.CommittedRevision
		committedRevs[i] = committed
		if step.internalStaging {
			if step.stagingFor != nil {
				activeStaging = &liveStagingState{
					step:         step,
					baseRev:      baseRev,
					committed:    committed,
					bytesWritten: res.BytesWritten,
					parentOpID:   parentOpID,
				}
			} else if activeStaging != nil && activeStaging.step.key == step.key {
				activeStaging = nil
			}
		} else {
			if activeStaging != nil {
				if m.source != nil && a.canonicalKey(*m.source) == activeStaging.step.key {
					activeStaging = nil
				} else {
					activeStaging.firstRealReplaced = true
				}
			}
			reportedMut := m
			if step.logicalSource != nil {
				srcCopy := *step.logicalSource
				reportedMut.source = &srcCopy
			}
			change := pythonruntime.PublishedChange{
				Target:            reportedMut.target,
				Operation:         reportedMut.op,
				PreviousTarget:    reportedMut.source,
				BaseRevision:      baseRev.Identity(),
				CommittedRevision: committed.Identity(),
				BytesWritten:      res.BytesWritten,
			}
			report.Published = append(report.Published, change)
			a.recordPublication(parentOpID, reportedMut, baseRev, &committed, res.BytesWritten, nil, false)
		}

		if err := a.pins.AdvanceAfterCommit(m.target, committed); err != nil {
			report.CleanCompletion = false
			report.PartialFailure = err
			report.PartialFailureError = err.Error()
			return report, err
		}
		if m.source != nil {
			_ = a.pins.AdvanceAfterCommit(*m.source, DocumentRevision{
				RootID: m.source.RootID,
				Branch: m.source.Branch,
				Absent: true,
			})
		}

		// Clear finished non-staging entries from the overlay so continuing
		// contexts observe the committed state fresh.
		if !step.internalStaging {
			a.mu.Lock()
			delete(a.overlay, m.key)
			if m.op == pythonruntime.WorkspaceDelete {
				delete(a.diskRemovals, m.key)
			}
			if m.source != nil {
				srcKey := a.canonicalKey(*m.source)
				if ov, ok := a.overlay[srcKey]; ok && ov.kind == nodeTombstone {
					delete(a.overlay, srcKey)
				}
			}
			a.mu.Unlock()
		}
	}
	a.mu.Lock()
	clear(a.diskRemovals)
	a.mu.Unlock()

	return report, nil
}

func (n *overlayNode) timeMutationLocked(key CanonicalKey) (survivingMutation, bool) {
	if n.kind == nodeTombstone || !n.metadataModified || (!n.atimeExplicit && !n.mtimeExplicit) {
		return survivingMutation{}, false
	}
	m := survivingMutation{
		key:              key,
		seq:              n.metadataSeq,
		op:               "set_times",
		target:           n.target,
		isDir:            n.kind == nodeDir,
		parentOpID:       n.metadataParentOpID,
		writeOriginFrame: n.writeOriginFrame,
		flushCloseFrame:  n.flushCloseFrame,
	}
	if m.parentOpID == "" {
		m.parentOpID = n.parentOpID
	}
	// Publish file times after content. Directory times follow all children.
	if !m.isDir && m.seq <= n.mutationSeq {
		m.seq = n.mutationSeq + 1
	}
	if n.atimeExplicit {
		t := n.accessTime
		m.accessTime = &t
	}
	if n.mtimeExplicit {
		t := n.modTime
		m.modifyTime = &t
	}
	return m, true
}

func (t *RevisionPinTable) pinnedBase(target pythonruntime.CanonicalTarget) DocumentRevision {
	if pin, ok := t.Get(target); ok {
		return pin.BaseRevision
	}
	return absentDocumentRevision(target)
}

func (a *OverlayAdapter) publishPlannedStep(ctx context.Context, step plannedStep, baseRev, srcBase DocumentRevision) (PublishResult, DocumentRevision, error) {
	m := step.survivingMutation
	switch m.op {
	case pythonruntime.WorkspaceCreate, pythonruntime.WorkspaceWrite:
		res, err := a.store.PublishWrite(ctx, PublishWriteRequest{
			Target:                    m.target,
			BaseRevision:              baseRev,
			ContentSource:             step.contentSource,
			ContentSourceBaseRevision: step.contentSourceBase,
			Bytes:                     m.data,
			Mode:                      m.mode,
			Create:                    m.op == pythonruntime.WorkspaceCreate,
			ReplaceMode:               m.replaceMode,
			InternalStaging:           step.internalStaging,
		})
		return res, baseRev, err
	case pythonruntime.WorkspaceDelete:
		res, err := a.store.PublishDelete(ctx, PublishDeleteRequest{
			Target:          m.target,
			BaseRevision:    baseRev,
			IsDir:           m.isDir,
			InternalStaging: step.internalStaging,
			StagingKind:     step.stagingKind,
		})
		return res, baseRev, err
	case "set_times":
		res, err := a.store.PublishSetTimes(ctx, PublishSetTimesRequest{
			Target:       m.target,
			BaseRevision: baseRev,
			Access:       m.accessTime,
			Modify:       m.modifyTime,
			IsDir:        m.isDir,
		})
		return res, baseRev, err
	case pythonruntime.WorkspaceMove:
		res, err := a.store.PublishMove(ctx, PublishMoveRequest{
			Source:             *m.source,
			SourceBaseRevision: srcBase,
			Target:             m.target,
			TargetBaseRevision: baseRev,
			HasModifiedBytes:   m.hasModifiedBytes,
			Bytes:              m.data,
			Mode:               m.mode,
			InternalStaging:    step.internalStaging,
			LogicalSource:      step.logicalSource,
			CycleReviewMoves:   step.cycleReviewMoves,
		})
		return res, baseRev, err
	case pythonruntime.WorkspaceMkdir:
		res, err := a.store.PublishMkdir(ctx, PublishMkdirRequest{
			Target:       m.target,
			BaseRevision: baseRev,
			Mode:         m.mode,
		})
		return res, baseRev, err
	default:
		return PublishResult{}, baseRev, errors.New("unsupported settlement mutation operation: " + m.op)
	}
}

func (a *OverlayAdapter) recordPublication(parentOpID string, m survivingMutation, baseRev DocumentRevision, committed *DocumentRevision, bytesWritten int64, conflict *pythonruntime.RevisionConflict, partialFailure bool) {
	if a.evidence == nil {
		return
	}
	a.mu.Lock()
	opID := a.allocOpIDLocked()
	a.mu.Unlock()
	var prevCopy *pythonruntime.CanonicalTarget
	if m.source != nil {
		c := *m.source
		prevCopy = &c
	}
	count := 0
	if committed != nil && m.hasModifiedBytes && !m.isDir {
		count = secretmatch.CountReferenceTokens(m.data)
	}
	a.evidence.RecordPublication(PublicationRecord{
		ReferenceCount:    count,
		ExecutionID:       a.executionID,
		OperationID:       opID,
		ParentOperationID: parentOpID,
		Target:            m.target,
		Operation:         m.op,
		IsDir:             m.isDir,
		PreviousTarget:    prevCopy,
		BaseRevision:      baseRev,
		CommittedRevision: committed,
		BytesWritten:      bytesWritten,
		Conflict:          conflict,
		PartialFailure:    partialFailure,
		WriteOriginFrame:  m.writeOriginFrame,
		FlushCloseFrame:   m.flushCloseFrame,
		RecordedAt:        a.now().UTC(),
	})
}

func recordSettleStepFailure(
	a *OverlayAdapter,
	report *pythonruntime.SettlementReport,
	activeStaging *liveStagingState,
	step plannedStep,
	res PublishResult,
	baseRev DocumentRevision,
	parentOpID string,
	err error,
) error {
	m := step.survivingMutation
	if activeStaging != nil {
		stMut := activeStaging.step.survivingMutation
		report.Published = append(report.Published, pythonruntime.PublishedChange{
			Target:            stMut.target,
			Operation:         stMut.op,
			PreviousTarget:    stMut.source,
			BaseRevision:      activeStaging.baseRev.Identity(),
			CommittedRevision: activeStaging.committed.Identity(),
			BytesWritten:      activeStaging.bytesWritten,
		})
		a.recordPublication(activeStaging.parentOpID, stMut, activeStaging.baseRev, &activeStaging.committed, activeStaging.bytesWritten, nil, true)
		err = fmt.Errorf("%w (staging path %s holds content for %s)", err, stMut.target.RelPath, activeStaging.step.stagingFor.RelPath)
	}
	// Record any change that actually took effect (e.g. post-rename sync or
	// journal failure, or modified-bytes move failing on source cleanup) so
	// reported effects always agree with disk state.
	if res.Outcome == PublishOutcomeChanged {
		committed := res.CommittedRevision
		partialOp := m.op
		var prevTarget *pythonruntime.CanonicalTarget
		if partialOp == pythonruntime.WorkspaceMove {
			if m.hasModifiedBytes {
				if baseRev.Absent {
					partialOp = pythonruntime.WorkspaceCreate
				} else {
					partialOp = pythonruntime.WorkspaceWrite
				}
			} else if step.logicalSource != nil {
				prevTarget = step.logicalSource
			} else {
				prevTarget = m.source
			}
		}
		report.Published = append(report.Published, pythonruntime.PublishedChange{
			Target:            m.target,
			Operation:         partialOp,
			PreviousTarget:    prevTarget,
			BaseRevision:      baseRev.Identity(),
			CommittedRevision: committed.Identity(),
			BytesWritten:      res.BytesWritten,
		})
		a.recordPublication(parentOpID, survivingMutation{
			key:              m.key,
			seq:              m.seq,
			op:               partialOp,
			target:           m.target,
			source:           prevTarget,
			data:             m.data,
			hasModifiedBytes: m.hasModifiedBytes,
			mode:             m.mode,
			parentOpID:       m.parentOpID,
			writeOriginFrame: m.writeOriginFrame,
			flushCloseFrame:  m.flushCloseFrame,
		}, baseRev, &committed, res.BytesWritten, nil, true)
		_ = a.pins.AdvanceAfterCommit(m.target, committed)
	}
	var conflictErr *RevisionConflictError
	conflict := res.Conflict
	if conflict == nil && errors.As(err, &conflictErr) {
		c := conflictErr.Conflict
		conflict = &c
	}
	if conflict != nil {
		report.Conflicts = append(report.Conflicts, *conflict)
	}
	report.CleanCompletion = false
	report.PartialFailure = err
	report.PartialFailureError = err.Error()
	a.recordPublication(parentOpID, m, baseRev, nil, 0, conflict, len(report.Published) > 0)
	return err
}

func rollbackUnusedStaging(ctx context.Context, store DocumentStore, activeStaging *liveStagingState) *liveStagingState {
	if activeStaging == nil || activeStaging.firstRealReplaced {
		return activeStaging
	}
	switch activeStaging.step.stagingKind {
	case StagingNone:
		return activeStaging
	case StagingCopy:
		if _, rmErr := store.PublishDelete(ctx, PublishDeleteRequest{
			Target:          activeStaging.step.target,
			BaseRevision:    activeStaging.committed,
			InternalStaging: true,
			StagingKind:     StagingCopy,
		}); rmErr == nil {
			return nil
		}
	case StagingOriginal:
		// An original staging entry is never deleted; before any other entry
		// has been replaced, try moving it back to its original place.
		if activeStaging.step.source != nil {
			origPlace := *activeStaging.step.source
			if _, mvErr := store.PublishMove(ctx, PublishMoveRequest{
				Source:             activeStaging.step.target,
				SourceBaseRevision: activeStaging.committed,
				Target:             origPlace,
				TargetBaseRevision: absentDocumentRevision(origPlace),
				InternalStaging:    true,
			}); mvErr == nil {
				return nil
			}
		}
	}
	return activeStaging
}

func verifyPlanPreChecks(ctx context.Context, store DocumentStore, preChecks []planVersionCheck, report *pythonruntime.SettlementReport) error {
	for _, chk := range preChecks {
		conflict, checkErr := verifyTargetRevision(ctx, store, chk.target, chk.base)
		if checkErr != nil {
			report.CleanCompletion = false
			report.PartialFailure = checkErr
			report.PartialFailureError = checkErr.Error()
			return checkErr
		}
		if conflict != nil {
			conflictErr := &RevisionConflictError{Conflict: *conflict}
			report.CleanCompletion = false
			report.Conflicts = append(report.Conflicts, *conflict)
			report.PartialFailure = conflictErr
			report.PartialFailureError = conflictErr.Error()
			return conflictErr
		}
	}
	return nil
}
