package pythondocuments

import (
	"context"
	"fmt"
	"path"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

const maxStagingAttempts = 1024

func buildCycleSteps(
	ctx context.Context,
	cyc []*endStateEntry,
	st overlayEndState,
	fm folderMoveMap,
	deletedBeforeEntry map[CanonicalKey]bool,
	pins *RevisionPinTable,
	store DocumentStore,
	keyFn func(pythonruntime.CanonicalTarget) CanonicalKey,
	origPin func(pythonruntime.CanonicalTarget) DocumentRevision,
	usedStaging map[CanonicalKey]bool,
) ([]plannedStep, error) {
	usesDiskMove := false
	for _, e := range cyc {
		if movesOnDisk(e.kind) {
			usesDiskMove = true
			break
		}
	}
	stagingTarget, err := allocStagingTarget(ctx, cyc[0].key, st, fm, pins, store, keyFn, usedStaging)
	if err != nil {
		return nil, err
	}
	stagingKey := keyFn(stagingTarget)
	if !usesDiskMove {
		return buildFileCycleSteps(cyc, st, deletedBeforeEntry, stagingTarget, stagingKey, keyFn, origPin), nil
	}
	return buildDirCycleSteps(cyc, stagingTarget, stagingKey, origPin), nil
}

func buildFileCycleSteps(
	cyc []*endStateEntry,
	st overlayEndState,
	deletedBeforeEntry map[CanonicalKey]bool,
	stagingTarget pythonruntime.CanonicalTarget,
	stagingKey CanonicalKey,
	keyFn func(pythonruntime.CanonicalTarget) CanonicalKey,
	origPin func(pythonruntime.CanonicalTarget) DocumentRevision,
) []plannedStep {
	m := len(cyc)
	last := cyc[m-1]
	heldFor := last.target
	out := make([]plannedStep, 0, m+2)
	out = append(out, plannedStep{
		survivingMutation: survivingMutation{
			key:              stagingKey,
			seq:              last.seq,
			op:               pythonruntime.WorkspaceCreate,
			target:           stagingTarget,
			data:             last.data,
			hasModifiedBytes: true,
			mode:             last.mode,
			parentOpID:       last.parentOpID,
			writeOriginFrame: last.writeOriginFrame,
			flushCloseFrame:  last.flushCloseFrame,
		},
		targetBase:         absentDocumentRevision(stagingTarget),
		targetBaseFromStep: -1,
		sourceBaseFromStep: -1,
		internalStaging:    true,
		stagingKind:        StagingCopy,
		stagingFor:         &heldFor,
	})
	for _, e := range cyc {
		tb := targetBaseForEntry(st, e, nil, deletedBeforeEntry, keyFn, origPin)
		op := pythonruntime.WorkspaceWrite
		if tb.Absent {
			op = pythonruntime.WorkspaceCreate
		}
		out = append(out, plannedStep{
			survivingMutation: survivingMutation{
				key:              e.key,
				seq:              e.seq,
				op:               op,
				target:           e.target,
				data:             e.data,
				hasModifiedBytes: true,
				replaceMode:      true,
				mode:             e.mode,
				parentOpID:       e.parentOpID,
				writeOriginFrame: e.writeOriginFrame,
				flushCloseFrame:  e.flushCloseFrame,
			},
			targetBase:         tb,
			targetBaseFromStep: -1,
			sourceBaseFromStep: -1,
		})
	}
	out = append(out, plannedStep{
		survivingMutation: survivingMutation{
			key:        stagingKey,
			seq:        last.seq,
			op:         pythonruntime.WorkspaceDelete,
			target:     stagingTarget,
			parentOpID: last.parentOpID,
		},
		targetBase:         absentDocumentRevision(stagingTarget),
		targetBaseFromStep: 0,
		sourceBaseFromStep: -1,
		internalStaging:    true,
		stagingKind:        StagingCopy,
	})
	return out
}

func buildDirCycleSteps(
	cyc []*endStateEntry,
	stagingTarget pythonruntime.CanonicalTarget,
	stagingKey CanonicalKey,
	origPin func(pythonruntime.CanonicalTarget) DocumentRevision,
) []plannedStep {
	m := len(cyc)
	out := make([]plannedStep, 0, m+1)
	src0 := cyc[0].target
	origAt0 := cyc[m-1] // cyc[m-1] originated from cyc[0].target
	heldFor := origAt0.target
	reviewMoves := make([]PublishMovePair, 0, m)
	for _, e := range cyc {
		if e.sourceKind == entrySourceExplicit {
			reviewMoves = append(reviewMoves, PublishMovePair{
				Source: e.sourcePath,
				Target: e.target,
			})
		}
	}
	out = append(out, plannedStep{
		survivingMutation: survivingMutation{
			key:        stagingKey,
			seq:        origAt0.seq,
			op:         pythonruntime.WorkspaceMove,
			target:     stagingTarget,
			source:     &src0,
			mode:       origAt0.mode,
			isDir:      origAt0.kind == nodeDir,
			parentOpID: origAt0.parentOpID,
		},
		targetBase:         absentDocumentRevision(stagingTarget),
		sourceBase:         origPin(origAt0.diskOrigin),
		targetBaseFromStep: -1,
		sourceBaseFromStep: -1,
		internalStaging:    true,
		stagingKind:        StagingOriginal,
		stagingFor:         &heldFor,
		cycleReviewMoves:   reviewMoves,
	})
	for i := 0; i < m-1; i++ {
		e := cyc[i]
		src := e.sourcePath
		srcBase := origPin(e.diskOrigin)
		out = append(out, plannedStep{
			survivingMutation: survivingMutation{
				key:              e.key,
				seq:              e.seq,
				op:               pythonruntime.WorkspaceMove,
				target:           e.target,
				source:           &src,
				data:             e.data,
				hasModifiedBytes: !movesOnDisk(e.kind) && (e.modified || srcBase.UnsavedDraft),
				mode:             e.mode,
				isDir:            e.kind == nodeDir,
				parentOpID:       e.parentOpID,
				writeOriginFrame: e.writeOriginFrame,
				flushCloseFrame:  e.flushCloseFrame,
			},
			targetBase:         absentDocumentRevision(e.target),
			sourceBase:         srcBase,
			targetBaseFromStep: -1,
			sourceBaseFromStep: -1,
		})
	}
	last := cyc[m-1]
	stagingSrc := stagingTarget
	logicalSrc := src0
	out = append(out, plannedStep{
		survivingMutation: survivingMutation{
			key:              last.key,
			seq:              last.seq,
			op:               pythonruntime.WorkspaceMove,
			target:           last.target,
			source:           &stagingSrc,
			data:             last.data,
			hasModifiedBytes: !movesOnDisk(last.kind) && (last.modified || origPin(last.diskOrigin).UnsavedDraft),
			mode:             last.mode,
			isDir:            last.kind == nodeDir,
			parentOpID:       last.parentOpID,
			writeOriginFrame: last.writeOriginFrame,
			flushCloseFrame:  last.flushCloseFrame,
		},
		targetBase:         absentDocumentRevision(last.target),
		sourceBase:         absentDocumentRevision(stagingTarget),
		targetBaseFromStep: -1,
		sourceBaseFromStep: 0,
		logicalSource:      &logicalSrc,
	})
	return out
}

// allocStagingTarget picks an unused .pw-settle-N path; on mid-step failure
// the staging entry intentionally remains (never swept) because it may hold
// the only copy of an entry's content.
func allocStagingTarget(
	ctx context.Context,
	near CanonicalKey,
	st overlayEndState,
	fm folderMoveMap,
	pins *RevisionPinTable,
	store DocumentStore,
	keyFn func(pythonruntime.CanonicalTarget) CanonicalKey,
	used map[CanonicalKey]bool,
) (pythonruntime.CanonicalTarget, error) {
	dir := path.Dir(cleanRelPath(near.RelPath))
	if dir == "." {
		dir = ""
	}
	for n := 1; n <= maxStagingAttempts; n++ {
		name := fmt.Sprintf(".pw-settle-%d", n)
		rel := name
		if dir != "" {
			rel = dir + "/" + name
		}
		cand := pythonruntime.CanonicalTarget{
			Namespace: near.Namespace,
			RootID:    near.RootID,
			Branch:    near.Branch,
			RelPath:   rel,
		}
		k := keyFn(cand)
		if used[k] || st.filled[k] {
			continue
		}
		if _, isDel := st.deletes[k]; isDel {
			continue
		}
		if _, pinned := pins.Get(cand); pinned {
			continue
		}
		// Check where the parent folder's content comes from on disk so a
		// pre-existing staging file inside a renamed parent folder is avoided.
		if diskCand, hasDiskOrigin := fm.finalToDisk(cand); hasDiskOrigin {
			dk := keyFn(diskCand)
			if dk != k {
				if _, isDel := st.deletes[dk]; isDel {
					continue
				}
				if _, pinned := pins.Get(diskCand); pinned {
					continue
				}
			}
			if store != nil {
				_, errno := store.StatDocument(ctx, diskCand)
				switch errno {
				case pythonruntime.ErrnoENOENT:
					// Free slot.
				case pythonruntime.ErrnoSuccess:
					continue
				default:
					return pythonruntime.CanonicalTarget{}, fmt.Errorf("stat settlement staging path %s: %w", diskCand.RelPath, errno)
				}
			}
		}
		used[k] = true
		return cand, nil
	}
	return pythonruntime.CanonicalTarget{}, fmt.Errorf("exhausted settlement staging names near %s", near.RelPath)
}
