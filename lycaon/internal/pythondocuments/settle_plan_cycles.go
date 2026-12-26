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
	pins *RevisionPinTable,
	store DocumentStore,
	keyFn func(pythonruntime.CanonicalTarget) CanonicalKey,
	origPin func(pythonruntime.CanonicalTarget) DocumentRevision,
	usedStaging map[CanonicalKey]bool,
) ([]plannedStep, error) {
	hasDir := false
	for _, e := range cyc {
		if e.kind == nodeDir {
			hasDir = true
			break
		}
	}
	stagingTarget, err := allocStagingTarget(ctx, cyc[0].key, st, pins, store, keyFn, usedStaging)
	if err != nil {
		return nil, err
	}
	stagingKey := keyFn(stagingTarget)
	if !hasDir {
		return buildFileCycleSteps(cyc, stagingTarget, stagingKey, origPin), nil
	}
	return buildDirCycleSteps(cyc, stagingTarget, stagingKey, origPin), nil
}

func buildFileCycleSteps(
	cyc []*endStateEntry,
	stagingTarget pythonruntime.CanonicalTarget,
	stagingKey CanonicalKey,
	origPin func(pythonruntime.CanonicalTarget) DocumentRevision,
) []plannedStep {
	m := len(cyc)
	last := cyc[m-1]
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
	})
	for _, e := range cyc {
		tb := origPin(e.target)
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
		sourceBase:         origPin(src0),
		targetBaseFromStep: -1,
		sourceBaseFromStep: -1,
		internalStaging:    true,
	})
	for i := 0; i < m-1; i++ {
		e := cyc[i]
		src := *e.origin
		srcBase := origPin(src)
		out = append(out, plannedStep{
			survivingMutation: survivingMutation{
				key:              e.key,
				seq:              e.seq,
				op:               pythonruntime.WorkspaceMove,
				target:           e.target,
				source:           &src,
				data:             e.data,
				hasModifiedBytes: e.kind != nodeDir && (e.modified || srcBase.UnsavedDraft),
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
	out = append(out, plannedStep{
		survivingMutation: survivingMutation{
			key:              last.key,
			seq:              last.seq,
			op:               pythonruntime.WorkspaceMove,
			target:           last.target,
			source:           &stagingSrc,
			data:             last.data,
			hasModifiedBytes: last.kind != nodeDir && (last.modified || origPin(cyc[0].target).UnsavedDraft),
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
	})
	return out
}

func allocStagingTarget(
	ctx context.Context,
	near CanonicalKey,
	st overlayEndState,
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
		if store != nil {
			_, errno := store.StatDocument(ctx, cand)
			switch errno {
			case pythonruntime.ErrnoENOENT:
				// Free slot.
			case pythonruntime.ErrnoSuccess:
				continue
			default:
				return pythonruntime.CanonicalTarget{}, fmt.Errorf("stat settlement staging path %s: %w", cand.RelPath, errno)
			}
		}
		used[k] = true
		return cand, nil
	}
	return pythonruntime.CanonicalTarget{}, fmt.Errorf("exhausted settlement staging names near %s", near.RelPath)
}
