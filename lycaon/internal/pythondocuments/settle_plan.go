package pythondocuments

import (
	"context"
	"io/fs"
	"sort"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

type planVersionCheck struct {
	target pythonruntime.CanonicalTarget
	base   DocumentRevision
}

type plannedStep struct {
	survivingMutation
	targetBase         DocumentRevision
	sourceBase         DocumentRevision
	contentSource      *pythonruntime.CanonicalTarget // non-nil when a write/create carries content from another file
	contentSourceBase  DocumentRevision
	targetBaseFromStep int // >= 0: use committed revision of that earlier plan step
	sourceBaseFromStep int // >= 0: use committed revision of that earlier plan step
	internalStaging    bool
	stagingKind        StagingKind
	stagingFor         *pythonruntime.CanonicalTarget // non-nil on staging create/move: whose content is held
	logicalSource      *pythonruntime.CanonicalTarget // non-nil when Source is staging: logical PreviousTarget
	cycleReviewMoves   []PublishMovePair              // non-empty on dir/symlink cycle step 0: real moves to review first
}

type entrySourceKind uint8

const (
	// entrySourceNone means the entry's content does not come from another
	// workspace entry (created or edited in place).
	entrySourceNone entrySourceKind = iota
	// entrySourceCarriedWithFolder means the entry moves along with an
	// enclosing renamed folder; its version is checked at the target after the
	// folder arrives.
	entrySourceCarriedWithFolder
	// entrySourceExplicit means the entry's content comes from sourcePath
	// (the path it holds when the step runs), pinned against diskOrigin.
	entrySourceExplicit
)

type endStateEntry struct {
	key        CanonicalKey
	seq        uint64
	kind       nodeKind
	target     pythonruntime.CanonicalTarget
	origin     *pythonruntime.CanonicalTarget // raw overlay origin, resolved once by resolveMovedOrigins
	originKey  CanonicalKey
	// Resolved once by resolveMovedOrigins; read by planning, ordering, and step builders.
	sourceKind             entrySourceKind
	sourcePath             pythonruntime.CanonicalTarget
	sourceKey              CanonicalKey
	diskOrigin             pythonruntime.CanonicalTarget
	diskOriginKey          CanonicalKey
	sourceBeforeFolderMove bool
	dependsOnDirTarget     *CanonicalKey
	data                   []byte
	modified               bool
	created                bool
	mode                   fs.FileMode
	parentOpID             string
	writeOriginFrame       *pythonruntime.DeclaredFrame
	flushCloseFrame        *pythonruntime.DeclaredFrame
}

func movesOnDisk(kind nodeKind) bool {
	return kind == nodeDir || kind == nodeSymlink
}

type overlayEndState struct {
	filled    map[CanonicalKey]bool
	entries   map[CanonicalKey]*endStateEntry
	deletes   map[CanonicalKey]*endStateEntry
	fileTimes []survivingMutation
	dirTimes  []survivingMutation
}

func collectDiscardedTargetsLocked(a *OverlayAdapter) []pythonruntime.CanonicalTarget {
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
			// Tombstones in a.overlay are view-only; disk removals are tracked in a.diskRemovals.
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
	for k, d := range a.diskRemovals {
		if k.Namespace != pythonruntime.NamespaceWorkspace || subsumedSources[k] {
			continue
		}
		items = append(items, item{seq: d.seq, key: k, target: d.origin})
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

func captureOverlayEndState(a *OverlayAdapter) overlayEndState {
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
			// Overlay tombstones only mask the view; disk removals live in a.diskRemovals.
			continue
		}

		st.filled[k] = true
		hasOrigin := origin != nil
		var originCopy *pythonruntime.CanonicalTarget
		var originKey CanonicalKey
		if hasOrigin {
			c := *origin
			originCopy = &c
			originKey = a.canonicalKey(c)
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
			if origin != nil {
				c := *origin
				times.timesOrigin = &c
			} else if !created {
				if hostOrig, ok := hostOriginForOverlay(a.overlay, a.canonicalKey, target); ok {
					c := hostOrig
					times.timesOrigin = &c
				}
			}
			if times.isDir {
				st.dirTimes = append(st.dirTimes, times)
			} else {
				st.fileTimes = append(st.fileTimes, times)
			}
		}
	}
	for k, d := range a.diskRemovals {
		if k.Namespace != pythonruntime.NamespaceWorkspace {
			continue
		}
		orig := d.origin
		st.deletes[k] = &endStateEntry{
			key:              k,
			seq:              d.seq,
			kind:             nodeTombstone,
			target:           d.origin,
			diskOrigin:       orig,
			diskOriginKey:    k,
			mode:             d.mode,
			parentOpID:       d.parentOpID,
			writeOriginFrame: d.writeOriginFrame,
			flushCloseFrame:  d.flushCloseFrame,
		}
	}
	return st
}

// buildSettlementPlan constructs the complete, ordered host publication plan
// once from the program's final overlay state and original revision pins,
// along with every pre-settlement target and origin revision the plan rests on.
func buildSettlementPlan(
	ctx context.Context,
	st overlayEndState,
	pins *RevisionPinTable,
	store DocumentStore,
	keyFn func(pythonruntime.CanonicalTarget) CanonicalKey,
) ([]plannedStep, []planVersionCheck, error) {
	if len(st.entries) == 0 && len(st.deletes) == 0 && len(st.fileTimes) == 0 && len(st.dirTimes) == 0 {
		return nil, nil, nil
	}

	var checks []planVersionCheck
	seenChecks := make(map[CanonicalKey]bool)
	addCheck := func(target pythonruntime.CanonicalTarget, base DocumentRevision) {
		k := keyFn(target)
		if seenChecks[k] {
			return
		}
		seenChecks[k] = true
		checks = append(checks, planVersionCheck{target: target, base: base})
	}
	origPin := func(target pythonruntime.CanonicalTarget) DocumentRevision {
		rev := pins.pinnedBase(target)
		addCheck(target, rev)
		return rev
	}
	resolveMovedOrigins(&st, keyFn)
	if len(st.entries) == 0 && len(st.deletes) == 0 && len(st.fileTimes) == 0 && len(st.dirTimes) == 0 {
		return nil, nil, nil
	}

	sortedKeys := sortedEntryKeys(st.entries)
	inCycle, cycles := findOriginCycles(st.entries, sortedKeys)

	vacatedByDiskMove := make(map[CanonicalKey]bool)
	for k, e := range st.entries {
		if !inCycle[k] && movesOnDisk(e.kind) && e.sourceKind == entrySourceExplicit {
			vacatedByDiskMove[e.sourceKey] = true
		}
	}

	ordered, deletedBeforeEntry, err := orderCondensedNodes(st, sortedKeys, inCycle, cycles)
	if err != nil {
		return nil, nil, err
	}

	var steps []plannedStep
	stepIndexByTarget := make(map[CanonicalKey]int)
	usedStaging := make(map[CanonicalKey]bool)
	for _, gn := range ordered {
		switch {
		case len(gn.cycle) > 0:
			cycStart := len(steps)
			cycSteps, err := buildCycleSteps(ctx, gn.cycle, st, deletedBeforeEntry, pins, store, keyFn, origPin, usedStaging)
			if err != nil {
				return nil, nil, err
			}
			for _, e := range gn.cycle {
				if e.sourceKind != entrySourceNone {
					_ = origPin(e.diskOrigin)
				}
				_ = origPin(e.target)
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
			delBase := origPin(d.diskOrigin)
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
				targetBase:         delBase,
				targetBaseFromStep: -1,
				sourceBaseFromStep: -1,
			})
		default:
			step := buildNonCycleStep(gn.entry, st, vacatedByDiskMove, deletedBeforeEntry, keyFn, origPin)
			stepIndexByTarget[gn.entry.key] = len(steps)
			steps = append(steps, step)
		}
	}

	steps = appendTimeSteps(steps, st.fileTimes, stepIndexByTarget, origPin)
	steps = appendTimeSteps(steps, st.dirTimes, stepIndexByTarget, origPin)
	return steps, checks, nil
}

func buildNonCycleStep(
	e *endStateEntry,
	st overlayEndState,
	vacatedByDiskMove map[CanonicalKey]bool,
	deletedBeforeEntry map[CanonicalKey]bool,
	keyFn func(pythonruntime.CanonicalTarget) CanonicalKey,
	origPin func(pythonruntime.CanonicalTarget) DocumentRevision,
) plannedStep {
	targetBase := targetBaseForEntry(st, e, vacatedByDiskMove, deletedBeforeEntry, keyFn, origPin)

	if e.kind == nodeDir {
		if e.sourceKind == entrySourceExplicit {
			src := e.sourcePath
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
				sourceBase:         origPin(e.diskOrigin),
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

	if e.kind == nodeSymlink && e.sourceKind == entrySourceExplicit {
		src := e.sourcePath
		return plannedStep{
			survivingMutation: survivingMutation{
				key:              e.key,
				seq:              e.seq,
				op:               pythonruntime.WorkspaceMove,
				target:           e.target,
				source:           &src,
				mode:             e.mode,
				parentOpID:       e.parentOpID,
				writeOriginFrame: e.writeOriginFrame,
				flushCloseFrame:  e.flushCloseFrame,
			},
			targetBase:         targetBase,
			sourceBase:         origPin(e.diskOrigin),
			targetBaseFromStep: -1,
			sourceBaseFromStep: -1,
		}
	}

	// A regular file whose old name is filled again is never the source of a
	// removal or disk move.
	if e.sourceKind == entrySourceExplicit && !st.filled[e.sourceKey] {
		src := e.sourcePath
		srcBase := origPin(e.diskOrigin)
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
	var contentSource *pythonruntime.CanonicalTarget
	var contentSourceBase DocumentRevision
	if e.sourceKind == entrySourceExplicit {
		src := e.sourcePath
		contentSource = &src
		contentSourceBase = origPin(e.diskOrigin)
	}
	return plannedStep{
		survivingMutation: survivingMutation{
			key:              e.key,
			seq:              e.seq,
			op:               op,
			target:           e.target,
			data:             e.data,
			hasModifiedBytes: true,
			replaceMode:      e.sourceKind != entrySourceNone || e.created,
			mode:             e.mode,
			parentOpID:       e.parentOpID,
			writeOriginFrame: e.writeOriginFrame,
			flushCloseFrame:  e.flushCloseFrame,
		},
		targetBase:         targetBase,
		contentSource:      contentSource,
		contentSourceBase:  contentSourceBase,
		targetBaseFromStep: -1,
		sourceBaseFromStep: -1,
	}
}
