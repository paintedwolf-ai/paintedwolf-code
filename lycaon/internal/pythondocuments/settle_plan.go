package pythondocuments

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"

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

// buildSettlementPlan constructs the complete, ordered host publication plan
// once from the program's final overlay state and original revision pins.
func (a *OverlayAdapter) buildSettlementPlan(ctx context.Context) []plannedStep {
	a.mu.Lock()
	filled := make(map[CanonicalKey]bool, len(a.overlay))
	entries := make(map[CanonicalKey]*endStateEntry)
	deletes := make(map[CanonicalKey]*endStateEntry)
	var fileTimes []survivingMutation
	var dirTimes []survivingMutation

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
			deletes[k] = &endStateEntry{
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

		filled[k] = true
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

		hasMutation := false
		switch kind {
		case nodeDir:
			hasMutation = hasOrigin || created
		case nodeFile, nodeSymlink:
			hasMutation = hasOrigin || modified || created
		}
		if hasMutation {
			entries[k] = &endStateEntry{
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
				dirTimes = append(dirTimes, times)
			} else {
				fileTimes = append(fileTimes, times)
			}
		}
	}
	a.mu.Unlock()

	if len(entries) == 0 && len(deletes) == 0 && len(fileTimes) == 0 && len(dirTimes) == 0 {
		return nil
	}

	// Snapshot original host pins once so no later step checks against our own writes.
	origPin := func(target pythonruntime.CanonicalTarget) DocumentRevision {
		return a.pins.pinnedBase(target)
	}

	// Detect origin-dependency cycles among surviving entries.
	// An edge e -> entries[e.originKey] means e depends on what originally lay at e.originKey.
	inCycle := make(map[CanonicalKey]bool)
	var cycles [][]*endStateEntry
	visited := make(map[CanonicalKey]int) // 0=unvisited, 1=visiting, 2=done

	sortedKeys := make([]CanonicalKey, 0, len(entries))
	for k := range entries {
		sortedKeys = append(sortedKeys, k)
	}
	sort.Slice(sortedKeys, func(i, j int) bool {
		if entries[sortedKeys[i]].seq != entries[sortedKeys[j]].seq {
			return entries[sortedKeys[i]].seq < entries[sortedKeys[j]].seq
		}
		return sortedKeys[i].RelPath < sortedKeys[j].RelPath
	})

	for _, start := range sortedKeys {
		if visited[start] != 0 {
			continue
		}
		var stack []CanonicalKey
		indexInStack := make(map[CanonicalKey]int)
		cur := start
		for {
			if visited[cur] == 2 {
				break
			}
			if idx, onStack := indexInStack[cur]; onStack {
				cyc := make([]*endStateEntry, 0, len(stack)-idx)
				for _, ck := range stack[idx:] {
					inCycle[ck] = true
					cyc = append(cyc, entries[ck])
				}
				cycles = append(cycles, cyc)
				break
			}
			visited[cur] = 1
			indexInStack[cur] = len(stack)
			stack = append(stack, cur)
			e := entries[cur]
			if !e.hasOrigin {
				break
			}
			if _, ok := entries[e.originKey]; !ok {
				break
			}
			cur = e.originKey
		}
		for _, sk := range stack {
			visited[sk] = 2
		}
	}

	// Track which host paths are vacated by a directory move so a later directory
	// move or mkdir targeting that vacated path expects absence rather than the old dir.
	vacatedByDirMove := make(map[CanonicalKey]bool)
	for k, e := range entries {
		if !inCycle[k] && e.kind == nodeDir && e.hasOrigin {
			vacatedByDirMove[e.originKey] = true
		}
	}

	// Build nodes for topological ordering of non-cycle entries + deletes.
	// Each cycle is emitted as a self-contained group of steps.
	var steps []plannedStep
	stepIndexByTarget := make(map[CanonicalKey]int)
	usedStaging := make(map[CanonicalKey]bool)

	// 1. Emit non-cycle entries and deletes in topological dependency order.
	type graphNode struct {
		id         int
		seq        uint64
		relPath    string
		targetKey  CanonicalKey
		originKey  CanonicalKey
		hasOrigin  bool
		isDelete   bool
		isDir      bool
		isMkdir    bool
		entry      *endStateEntry
		deleteItem *endStateEntry
	}

	var nodes []*graphNode
	nodeByTarget := make(map[CanonicalKey]*graphNode)
	subsumedDeletes := make(map[CanonicalKey]bool)

	for _, k := range sortedKeys {
		if inCycle[k] {
			continue
		}
		e := entries[k]
		if e.hasOrigin && !filled[e.originKey] {
			subsumedDeletes[e.originKey] = true
		}
		gn := &graphNode{
			id:        len(nodes),
			seq:       e.seq,
			relPath:   k.RelPath,
			targetKey: k,
			originKey: e.originKey,
			hasOrigin: e.hasOrigin,
			isDir:     e.kind == nodeDir,
			isMkdir:   e.kind == nodeDir && !e.hasOrigin && e.created,
			entry:     e,
		}
		nodes = append(nodes, gn)
		nodeByTarget[k] = gn
	}

	delKeys := make([]CanonicalKey, 0, len(deletes))
	for k := range deletes {
		if subsumedDeletes[k] {
			continue
		}
		delKeys = append(delKeys, k)
	}
	sort.Slice(delKeys, func(i, j int) bool {
		if deletes[delKeys[i]].seq != deletes[delKeys[j]].seq {
			return deletes[delKeys[i]].seq < deletes[delKeys[j]].seq
		}
		return delKeys[i].RelPath < delKeys[j].RelPath
	})
	for _, k := range delKeys {
		d := deletes[k]
		gn := &graphNode{
			id:         len(nodes),
			seq:        d.seq,
			relPath:    k.RelPath,
			targetKey:  k,
			isDelete:   true,
			isDir:      d.mode&fs.ModeDir != 0,
			deleteItem: d,
		}
		nodes = append(nodes, gn)
		nodeByTarget[k] = gn
	}

	adj := make([][]int, len(nodes))
	inDeg := make([]int, len(nodes))
	edgeSet := make(map[[2]int]bool)
	addEdge := func(u, v int) {
		if u == v {
			return
		}
		pair := [2]int{u, v}
		if edgeSet[pair] {
			return
		}
		edgeSet[pair] = true
		adj[u] = append(adj[u], v)
		inDeg[v]++
	}

	for _, u := range nodes {
		// Origin-before-overwrite: u needs what lies at u.originKey before v overwrites u.originKey.
		if u.hasOrigin {
			if v, ok := nodeByTarget[u.originKey]; ok {
				addEdge(u.id, v.id)
			}
		}
		// Parent mkdir/dir-move before child creation/write/move.
		if !u.isDelete && u.isDir {
			for _, v := range nodes {
				if !v.isDelete && isStrictDescendantKey(u.targetKey, v.targetKey) {
					addEdge(u.id, v.id)
				}
			}
		}
		// Child delete or move-out before parent rmdir.
		if u.isDelete && u.isDir {
			for _, v := range nodes {
				if v.isDelete && isStrictDescendantKey(u.targetKey, v.targetKey) {
					addEdge(v.id, u.id)
				}
				if !v.isDelete && v.hasOrigin && isStrictDescendantKey(u.targetKey, v.originKey) {
					addEdge(v.id, u.id)
				}
			}
		}
	}

	// Deterministic Kahn topological sort.
	ready := make([]*graphNode, 0, len(nodes))
	for _, n := range nodes {
		if inDeg[n.id] == 0 {
			ready = append(ready, n)
		}
	}
	sortGraphNodes := func(s []*graphNode) {
		sort.Slice(s, func(i, j int) bool {
			if s[i].seq != s[j].seq {
				return s[i].seq < s[j].seq
			}
			return s[i].relPath < s[j].relPath
		})
	}
	sortGraphNodes(ready)

	var ordered []*graphNode
	for len(ready) > 0 {
		cur := ready[0]
		ready = ready[1:]
		ordered = append(ordered, cur)
		for _, nxt := range adj[cur.id] {
			inDeg[nxt]--
			if inDeg[nxt] == 0 {
				ready = append(ready, nodes[nxt])
			}
		}
		sortGraphNodes(ready)
	}
	// Fallback for any remaining nodes (should not happen since cycles were extracted).
	if len(ordered) < len(nodes) {
		seen := make(map[int]bool, len(ordered))
		for _, n := range ordered {
			seen[n.id] = true
		}
		for _, n := range nodes {
			if !seen[n.id] {
				ordered = append(ordered, n)
			}
		}
	}

	// Emit non-cycle mkdirs/moves/writes before cycles, then cycles, then deletes.
	// Wait: preserve topological order for non-cycle writes/moves/mkdirs, emit cycles
	// after any parent mkdirs they depend on, and emit deletes after everything else.
	var deleteNodes []*graphNode
	for _, gn := range ordered {
		if gn.isDelete {
			deleteNodes = append(deleteNodes, gn)
			continue
		}
		e := gn.entry
		step := a.buildNonCycleStep(e, filled, vacatedByDirMove, origPin)
		idx := len(steps)
		steps = append(steps, step)
		stepIndexByTarget[e.key] = idx
	}

	// 2. Emit each cycle using a fresh staging path so no content is lost on mid-step failure.
	for _, cyc := range cycles {
		cycStart := len(steps)
		cycSteps := a.buildCycleSteps(ctx, cyc, origPin, usedStaging)
		for _, st := range cycSteps {
			if st.targetBaseFromStep >= 0 {
				st.targetBaseFromStep += cycStart
			}
			if st.sourceBaseFromStep >= 0 {
				st.sourceBaseFromStep += cycStart
			}
			idx := len(steps)
			steps = append(steps, st)
			if !st.internalStaging {
				stepIndexByTarget[st.key] = idx
			}
		}
	}

	// 3. Emit surviving deletes (children before parents, already ordered by edges).
	for _, gn := range deleteNodes {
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
	}

	// 4. Emit file set_times after their content/move steps.
	sort.Slice(fileTimes, func(i, j int) bool {
		if fileTimes[i].seq != fileTimes[j].seq {
			return fileTimes[i].seq < fileTimes[j].seq
		}
		return fileTimes[i].key.RelPath < fileTimes[j].key.RelPath
	})
	for _, tm := range fileTimes {
		fromStep := -1
		if idx, ok := stepIndexByTarget[tm.key]; ok {
			fromStep = idx
		}
		steps = append(steps, plannedStep{
			survivingMutation:  tm,
			targetBase:         origPin(tm.target),
			targetBaseFromStep: fromStep,
			sourceBaseFromStep: -1,
		})
	}

	// 5. Emit directory set_times last.
	sort.Slice(dirTimes, func(i, j int) bool {
		if dirTimes[i].seq != dirTimes[j].seq {
			return dirTimes[i].seq < dirTimes[j].seq
		}
		return dirTimes[i].key.RelPath < dirTimes[j].key.RelPath
	})
	for _, tm := range dirTimes {
		fromStep := -1
		if idx, ok := stepIndexByTarget[tm.key]; ok {
			fromStep = idx
		}
		steps = append(steps, plannedStep{
			survivingMutation:  tm,
			targetBase:         origPin(tm.target),
			targetBaseFromStep: fromStep,
			sourceBaseFromStep: -1,
		})
	}

	return steps
}

func (a *OverlayAdapter) buildNonCycleStep(
	e *endStateEntry,
	filled map[CanonicalKey]bool,
	vacatedByDirMove map[CanonicalKey]bool,
	origPin func(pythonruntime.CanonicalTarget) DocumentRevision,
) plannedStep {
	targetBase := origPin(e.target)
	if vacatedByDirMove[e.key] {
		targetBase = absentDocumentRevision(e.target)
	}

	switch e.kind {
	case nodeDir:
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

	default: // nodeFile, nodeSymlink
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
}

func (a *OverlayAdapter) buildCycleSteps(
	ctx context.Context,
	cyc []*endStateEntry,
	origPin func(pythonruntime.CanonicalTarget) DocumentRevision,
	usedStaging map[CanonicalKey]bool,
) []plannedStep {
	// cyc is ordered such that cyc[i].originKey == cyc[(i+1)%m].key.
	m := len(cyc)
	hasDir := false
	for _, e := range cyc {
		if e.kind == nodeDir {
			hasDir = true
			break
		}
	}

	stagingTarget := a.allocStagingTarget(ctx, cyc[0].target, usedStaging)
	stagingKey := a.canonicalKey(stagingTarget)

	if !hasDir {
		// Pure file cycle: stage cyc[m-1]'s final content (which originated from cyc[0])
		// into stagingTarget, then write cyc[0], cyc[1], ..., cyc[m-1] checked against
		// their original pins (supporting both disk files and open editor documents),
		// then remove stagingTarget.
		// After every step, all m contents are preserved on disk / in open editor buffers.
		out := make([]plannedStep, 0, m+2)
		last := cyc[m-1]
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
			targetBaseFromStep: 0, // resolved relative to cycle start below
			sourceBaseFromStep: -1,
			internalStaging:    true,
		})
		return out
	}

	// Directory (or mixed file/dir) cycle: move cyc[0] to stagingTarget to vacate cyc[0],
	// move cyc[1] -> cyc[0], ..., cyc[m-1] -> cyc[m-2], then move stagingTarget -> cyc[m-1].
	out := make([]plannedStep, 0, m+1)
	src0 := cyc[0].target
	out = append(out, plannedStep{
		survivingMutation: survivingMutation{
			key:        stagingKey,
			seq:        cyc[0].seq,
			op:         pythonruntime.WorkspaceMove,
			target:     stagingTarget,
			source:     &src0,
			mode:       cyc[0].mode,
			isDir:      cyc[0].kind == nodeDir,
			parentOpID: cyc[0].parentOpID,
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
		sourceBaseFromStep: 0, // resolved relative to cycle start below
	})
	return out
}

func (a *OverlayAdapter) allocStagingTarget(ctx context.Context, near pythonruntime.CanonicalTarget, used map[CanonicalKey]bool) pythonruntime.CanonicalTarget {
	dir := path.Dir(cleanRelPath(near.RelPath))
	if dir == "." {
		dir = ""
	}
	for n := 1; ; n++ {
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
		k := a.canonicalKey(cand)
		if used[k] {
			continue
		}
		a.mu.Lock()
		_, inOv := a.overlay[k]
		a.mu.Unlock()
		if inOv {
			continue
		}
		if _, pinned := a.pins.Get(cand); pinned {
			continue
		}
		if a.store != nil {
			if _, errno := a.store.StatDocument(ctx, cand); errno != pythonruntime.ErrnoENOENT {
				continue
			}
		}
		used[k] = true
		return cand
	}
}

func isStrictDescendantKey(parent, child CanonicalKey) bool {
	if parent.Namespace != child.Namespace || parent.RootID != child.RootID || parent.Branch != child.Branch {
		return false
	}
	if parent.RelPath == "" {
		return child.RelPath != ""
	}
	return strings.HasPrefix(child.RelPath, parent.RelPath+"/")
}
