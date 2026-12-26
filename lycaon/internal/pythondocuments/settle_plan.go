package pythondocuments

import (
	"context"
	"io/fs"
	"sort"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

type plannedStep struct {
	survivingMutation
	targetBase         DocumentRevision
	sourceBase         DocumentRevision
	targetBaseFromStep int // >= 0: use committed revision of that earlier plan step
	sourceBaseFromStep int // >= 0: use committed revision of that earlier plan step
	internalStaging    bool
}

type endStateEntry struct {
	key              CanonicalKey
	seq              uint64
	kind             nodeKind
	target           pythonruntime.CanonicalTarget
	origin           *pythonruntime.CanonicalTarget
	originKey        CanonicalKey
	hasOrigin        bool
	data             []byte
	modified         bool
	created          bool
	mode             fs.FileMode
	parentOpID       string
	writeOriginFrame *pythonruntime.DeclaredFrame
	flushCloseFrame  *pythonruntime.DeclaredFrame
}

type overlayEndState struct {
	filled    map[CanonicalKey]bool
	entries   map[CanonicalKey]*endStateEntry
	deletes   map[CanonicalKey]*endStateEntry
	fileTimes []survivingMutation
	dirTimes  []survivingMutation
}

func (a *OverlayAdapter) collectDiscardedTargetsLocked() []pythonruntime.CanonicalTarget {
	subsumedSources := make(map[CanonicalKey]bool)
	for _, n := range a.overlay {
		if n.kind != nodeTombstone && n.originTarget != nil {
			subsumedSources[a.canonicalKey(*n.originTarget)] = true
		}
	}
	type item struct {
		seq    uint64
		key    CanonicalKey
		target pythonruntime.CanonicalTarget
	}
	var items []item
	for k, n := range a.overlay {
		if k.Namespace != pythonruntime.NamespaceWorkspace {
			continue
		}
		n.mu.Lock()
		kind := n.kind
		target := n.target
		origin := n.originTarget
		modified := n.contentModified
		created := n.createdInOverlay
		seq := n.mutationSeq
		times, setTimes := n.timeMutationLocked(k)
		n.mu.Unlock()

		switch kind {
		case nodeTombstone:
			if !subsumedSources[k] {
				items = append(items, item{seq: seq, key: k, target: target})
			}
		case nodeDir:
			if origin != nil || created {
				items = append(items, item{seq: seq, key: k, target: target})
			}
		case nodeFile, nodeSymlink:
			if origin != nil || modified || created {
				items = append(items, item{seq: seq, key: k, target: target})
			}
		}
		if setTimes {
			items = append(items, item{seq: times.seq, key: k, target: times.target})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].seq != items[j].seq {
			return items[i].seq < items[j].seq
		}
		return items[i].key.RelPath < items[j].key.RelPath
	})
	out := make([]pythonruntime.CanonicalTarget, len(items))
	for i, it := range items {
		out[i] = it.target
	}
	return out
}

func (a *OverlayAdapter) captureOverlayEndState() overlayEndState {
	a.mu.Lock()
	defer a.mu.Unlock()

	st := overlayEndState{
		filled:  make(map[CanonicalKey]bool, len(a.overlay)),
		entries: make(map[CanonicalKey]*endStateEntry),
		deletes: make(map[CanonicalKey]*endStateEntry),
	}
	for k, n := range a.overlay {
		if k.Namespace != pythonruntime.NamespaceWorkspace {
			continue
		}
		n.mu.Lock()
		kind := n.kind
		target := n.target
		data := append([]byte(nil), n.data...)
		mode := n.mode
		origin := n.originTarget
		modified := n.contentModified
		created := n.createdInOverlay
		seq := n.mutationSeq
		times, setTimes := n.timeMutationLocked(k)
		parentOpID := n.parentOpID
		wFrame := n.writeOriginFrame
		fcFrame := n.flushCloseFrame
		n.mu.Unlock()

		if kind == nodeTombstone {
			st.deletes[k] = &endStateEntry{
				key:              k,
				seq:              seq,
				kind:             kind,
				target:           target,
				mode:             mode,
				parentOpID:       parentOpID,
				writeOriginFrame: wFrame,
				flushCloseFrame:  fcFrame,
			}
			continue
		}

		st.filled[k] = true
		var originCopy *pythonruntime.CanonicalTarget
		var originKey CanonicalKey
		hasOrigin := false
		if origin != nil {
			ok := a.canonicalKey(*origin)
			if ok != k {
				c := *origin
				originCopy = &c
				originKey = ok
				hasOrigin = true
			}
		}

		hasMutation := (kind == nodeDir && (hasOrigin || created)) ||
			((kind == nodeFile || kind == nodeSymlink) && (hasOrigin || modified || created))
		if hasMutation {
			st.entries[k] = &endStateEntry{
				key:              k,
				seq:              seq,
				kind:             kind,
				target:           target,
				origin:           originCopy,
				originKey:        originKey,
				hasOrigin:        hasOrigin,
				data:             data,
				modified:         modified,
				created:          created,
				mode:             mode,
				parentOpID:       parentOpID,
				writeOriginFrame: wFrame,
				flushCloseFrame:  fcFrame,
			}
		}
		if setTimes {
			if times.isDir {
				st.dirTimes = append(st.dirTimes, times)
			} else {
				st.fileTimes = append(st.fileTimes, times)
			}
		}
	}
	return st
}

// buildSettlementPlan constructs the complete, ordered host publication plan
// once from the program's final overlay state and original revision pins.
func buildSettlementPlan(
	ctx context.Context,
	st overlayEndState,
	pins *RevisionPinTable,
	store DocumentStore,
	keyFn func(pythonruntime.CanonicalTarget) CanonicalKey,
) ([]plannedStep, error) {
	if len(st.entries) == 0 && len(st.deletes) == 0 && len(st.fileTimes) == 0 && len(st.dirTimes) == 0 {
		return nil, nil
	}

	origPin := func(target pythonruntime.CanonicalTarget) DocumentRevision {
		return pins.pinnedBase(target)
	}
	sortedKeys := sortedEntryKeys(st.entries)
	inCycle, cycles := findOriginCycles(st.entries, sortedKeys)

	vacatedByDirMove := make(map[CanonicalKey]bool)
	for k, e := range st.entries {
		if !inCycle[k] && e.kind == nodeDir && e.hasOrigin {
			vacatedByDirMove[e.originKey] = true
		}
	}

	ordered := orderCondensedNodes(st, sortedKeys, inCycle, cycles)

	var steps []plannedStep
	stepIndexByTarget := make(map[CanonicalKey]int)
	usedStaging := make(map[CanonicalKey]bool)
	for _, gn := range ordered {
		switch {
		case len(gn.cycle) > 0:
			cycStart := len(steps)
			cycSteps, err := buildCycleSteps(ctx, gn.cycle, st, pins, store, keyFn, origPin, usedStaging)
			if err != nil {
				return nil, err
			}
			for _, step := range cycSteps {
				if step.targetBaseFromStep >= 0 {
					step.targetBaseFromStep += cycStart
				}
				if step.sourceBaseFromStep >= 0 {
					step.sourceBaseFromStep += cycStart
				}
				if !step.internalStaging {
					stepIndexByTarget[step.key] = len(steps)
				}
				steps = append(steps, step)
			}
		case gn.isDelete:
			d := gn.deleteItem
			steps = append(steps, plannedStep{
				survivingMutation: survivingMutation{
					key:              d.key,
					seq:              d.seq,
					op:               pythonruntime.WorkspaceDelete,
					target:           d.target,
					isDir:            d.mode&fs.ModeDir != 0,
					parentOpID:       d.parentOpID,
					writeOriginFrame: d.writeOriginFrame,
					flushCloseFrame:  d.flushCloseFrame,
				},
				targetBase:         origPin(d.target),
				targetBaseFromStep: -1,
				sourceBaseFromStep: -1,
			})
		default:
			step := buildNonCycleStep(gn.entry, st.filled, vacatedByDirMove, origPin)
			stepIndexByTarget[gn.entry.key] = len(steps)
			steps = append(steps, step)
		}
	}

	steps = appendTimeSteps(steps, st.fileTimes, stepIndexByTarget, origPin)
	steps = appendTimeSteps(steps, st.dirTimes, stepIndexByTarget, origPin)
	return steps, nil
}

func buildNonCycleStep(
	e *endStateEntry,
	filled map[CanonicalKey]bool,
	vacatedByDirMove map[CanonicalKey]bool,
	origPin func(pythonruntime.CanonicalTarget) DocumentRevision,
) plannedStep {
	targetBase := origPin(e.target)
	if vacatedByDirMove[e.key] {
		targetBase = absentDocumentRevision(e.target)
	}

	if e.kind == nodeDir {
		if e.hasOrigin {
			src := *e.origin
			return plannedStep{
				survivingMutation: survivingMutation{
					key:              e.key,
					seq:              e.seq,
					op:               pythonruntime.WorkspaceMove,
					target:           e.target,
					source:           &src,
					mode:             e.mode,
					isDir:            true,
					parentOpID:       e.parentOpID,
					writeOriginFrame: e.writeOriginFrame,
					flushCloseFrame:  e.flushCloseFrame,
				},
				targetBase:         targetBase,
				sourceBase:         origPin(src),
				targetBaseFromStep: -1,
				sourceBaseFromStep: -1,
			}
		}
		return plannedStep{
			survivingMutation: survivingMutation{
				key:              e.key,
				seq:              e.seq,
				op:               pythonruntime.WorkspaceMkdir,
				target:           e.target,
				mode:             e.mode,
				isDir:            true,
				parentOpID:       e.parentOpID,
				writeOriginFrame: e.writeOriginFrame,
				flushCloseFrame:  e.flushCloseFrame,
			},
			targetBase:         targetBase,
			targetBaseFromStep: -1,
			sourceBaseFromStep: -1,
		}
	}

	// A name that the program fills again is never the source of a removal or disk move.
	if e.hasOrigin && !filled[e.originKey] {
		src := *e.origin
		srcBase := origPin(src)
		return plannedStep{
			survivingMutation: survivingMutation{
				key:              e.key,
				seq:              e.seq,
				op:               pythonruntime.WorkspaceMove,
				target:           e.target,
				source:           &src,
				data:             e.data,
				hasModifiedBytes: e.modified || srcBase.UnsavedDraft,
				mode:             e.mode,
				parentOpID:       e.parentOpID,
				writeOriginFrame: e.writeOriginFrame,
				flushCloseFrame:  e.flushCloseFrame,
			},
			targetBase:         targetBase,
			sourceBase:         srcBase,
			targetBaseFromStep: -1,
			sourceBaseFromStep: -1,
		}
	}

	op := pythonruntime.WorkspaceWrite
	if targetBase.Absent {
		op = pythonruntime.WorkspaceCreate
	}
	return plannedStep{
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
		targetBase:         targetBase,
		targetBaseFromStep: -1,
		sourceBaseFromStep: -1,
	}
}
