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

type planGraphNode struct {
	id         int
	seq        uint64
	relPath    string
	targetKey  CanonicalKey
	originKey  CanonicalKey
	hasOrigin  bool
	isDelete   bool
	isDir      bool
	entry      *endStateEntry
	deleteItem *endStateEntry
}

func sortedEntryKeys(entries map[CanonicalKey]*endStateEntry) []CanonicalKey {
	keys := make([]CanonicalKey, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if entries[keys[i]].seq != entries[keys[j]].seq {
			return entries[keys[i]].seq < entries[keys[j]].seq
		}
		return keys[i].RelPath < keys[j].RelPath
	})
	return keys
}

func findOriginCycles(entries map[CanonicalKey]*endStateEntry, sortedKeys []CanonicalKey) (map[CanonicalKey]bool, [][]*endStateEntry) {
	inCycle := make(map[CanonicalKey]bool)
	var cycles [][]*endStateEntry
	visited := make(map[CanonicalKey]int) // 0=unvisited, 1=visiting, 2=done

	for _, start := range sortedKeys {
		if visited[start] != 0 {
			continue
		}
		var stack []CanonicalKey
		indexInStack := make(map[CanonicalKey]int)
		cur := start
		for visited[cur] != 2 {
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
	return inCycle, cycles
}

func orderNonCycleNodes(st overlayEndState, sortedKeys []CanonicalKey, inCycle map[CanonicalKey]bool) []*planGraphNode {
	var nodes []*planGraphNode
	nodeByTarget := make(map[CanonicalKey]*planGraphNode)
	subsumedDeletes := make(map[CanonicalKey]bool)

	for _, k := range sortedKeys {
		if inCycle[k] {
			continue
		}
		e := st.entries[k]
		if e.hasOrigin && !st.filled[e.originKey] {
			subsumedDeletes[e.originKey] = true
		}
		gn := &planGraphNode{
			id:        len(nodes),
			seq:       e.seq,
			relPath:   k.RelPath,
			targetKey: k,
			originKey: e.originKey,
			hasOrigin: e.hasOrigin,
			isDir:     e.kind == nodeDir,
			entry:     e,
		}
		nodes = append(nodes, gn)
		nodeByTarget[k] = gn
	}

	delKeys := make([]CanonicalKey, 0, len(st.deletes))
	for k := range st.deletes {
		if !subsumedDeletes[k] {
			delKeys = append(delKeys, k)
		}
	}
	sort.Slice(delKeys, func(i, j int) bool {
		if st.deletes[delKeys[i]].seq != st.deletes[delKeys[j]].seq {
			return st.deletes[delKeys[i]].seq < st.deletes[delKeys[j]].seq
		}
		return delKeys[i].RelPath < delKeys[j].RelPath
	})
	for _, k := range delKeys {
		d := st.deletes[k]
		gn := &planGraphNode{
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

	adj, inDeg := buildNonCycleEdges(nodes, nodeByTarget)
	return kahnTopoSort(nodes, adj, inDeg)
}

func buildNonCycleEdges(nodes []*planGraphNode, nodeByTarget map[CanonicalKey]*planGraphNode) ([][]int, []int) {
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
		if u.hasOrigin {
			if v, ok := nodeByTarget[u.originKey]; ok {
				addEdge(u.id, v.id)
			}
		}
		if !u.isDelete && u.isDir {
			for _, v := range nodes {
				if !v.isDelete && isStrictDescendantKey(u.targetKey, v.targetKey) {
					addEdge(u.id, v.id)
				}
			}
		}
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
	return adj, inDeg
}

func kahnTopoSort(nodes []*planGraphNode, adj [][]int, inDeg []int) []*planGraphNode {
	ready := make([]*planGraphNode, 0, len(nodes))
	for _, n := range nodes {
		if inDeg[n.id] == 0 {
			ready = append(ready, n)
		}
	}
	sortReady := func() {
		sort.Slice(ready, func(i, j int) bool {
			if ready[i].seq != ready[j].seq {
				return ready[i].seq < ready[j].seq
			}
			return ready[i].relPath < ready[j].relPath
		})
	}
	sortReady()

	ordered := make([]*planGraphNode, 0, len(nodes))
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
		sortReady()
	}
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
	return ordered
}

func appendTimeSteps(
	steps []plannedStep,
	times []survivingMutation,
	stepIndexByTarget map[CanonicalKey]int,
	origPin func(pythonruntime.CanonicalTarget) DocumentRevision,
) []plannedStep {
	sort.Slice(times, func(i, j int) bool {
		if times[i].seq != times[j].seq {
			return times[i].seq < times[j].seq
		}
		return times[i].key.RelPath < times[j].key.RelPath
	})
	for _, tm := range times {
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

func buildCycleSteps(
	ctx context.Context,
	cyc []*endStateEntry,
	st overlayEndState,
	pins *RevisionPinTable,
	store DocumentStore,
	keyFn func(pythonruntime.CanonicalTarget) CanonicalKey,
	origPin func(pythonruntime.CanonicalTarget) DocumentRevision,
	usedStaging map[CanonicalKey]bool,
) []plannedStep {
	hasDir := false
	for _, e := range cyc {
		if e.kind == nodeDir {
			hasDir = true
			break
		}
	}
	stagingTarget := allocStagingTarget(ctx, cyc[0].key, st, pins, store, keyFn, usedStaging)
	stagingKey := keyFn(stagingTarget)
	if !hasDir {
		return buildFileCycleSteps(cyc, stagingTarget, stagingKey, origPin)
	}
	return buildDirCycleSteps(cyc, stagingTarget, stagingKey, origPin)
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
) pythonruntime.CanonicalTarget {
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
			if _, errno := store.StatDocument(ctx, cand); errno != pythonruntime.ErrnoENOENT {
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
