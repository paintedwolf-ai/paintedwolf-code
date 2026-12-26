package pythondocuments

import (
	"io/fs"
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
	cycle      []*endStateEntry
}

func (n *planGraphNode) targets() []CanonicalKey {
	if len(n.cycle) > 0 {
		out := make([]CanonicalKey, len(n.cycle))
		for i, e := range n.cycle {
			out[i] = e.key
		}
		return out
	}
	return []CanonicalKey{n.targetKey}
}

func (n *planGraphNode) origins() []CanonicalKey {
	if len(n.cycle) > 0 {
		out := make([]CanonicalKey, 0, len(n.cycle))
		for _, e := range n.cycle {
			if e.hasOrigin {
				out = append(out, e.originKey)
			}
		}
		return out
	}
	if n.hasOrigin {
		return []CanonicalKey{n.originKey}
	}
	return nil
}

func (n *planGraphNode) dirTargets() []CanonicalKey {
	if len(n.cycle) > 0 {
		var out []CanonicalKey
		for _, e := range n.cycle {
			if e.kind == nodeDir {
				out = append(out, e.key)
			}
		}
		return out
	}
	if !n.isDelete && n.isDir {
		return []CanonicalKey{n.targetKey}
	}
	return nil
}

func (n *planGraphNode) dirOrigins() []CanonicalKey {
	if len(n.cycle) > 0 {
		var out []CanonicalKey
		for _, e := range n.cycle {
			if e.kind == nodeDir && e.hasOrigin {
				out = append(out, e.originKey)
			}
		}
		return out
	}
	if !n.isDelete && n.isDir && n.hasOrigin {
		return []CanonicalKey{n.originKey}
	}
	return nil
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

func orderCondensedNodes(
	st overlayEndState,
	sortedKeys []CanonicalKey,
	inCycle map[CanonicalKey]bool,
	cycles [][]*endStateEntry,
) []*planGraphNode {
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

	for _, cyc := range cycles {
		minSeq := cyc[0].seq
		minRel := cyc[0].key.RelPath
		for _, e := range cyc[1:] {
			if e.seq < minSeq || (e.seq == minSeq && e.key.RelPath < minRel) {
				minSeq = e.seq
				minRel = e.key.RelPath
			}
		}
		gn := &planGraphNode{
			id:      len(nodes),
			seq:     minSeq,
			relPath: minRel,
			cycle:   cyc,
		}
		nodes = append(nodes, gn)
		for _, e := range cyc {
			nodeByTarget[e.key] = gn
		}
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

	adj, inDeg := buildCondensedEdges(nodes, nodeByTarget)
	return kahnTopoSort(nodes, adj, inDeg)
}

func buildCondensedEdges(nodes []*planGraphNode, nodeByTarget map[CanonicalKey]*planGraphNode) ([][]int, []int) {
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
		if len(u.cycle) == 0 && u.hasOrigin {
			if v, ok := nodeByTarget[u.originKey]; ok {
				addEdge(u.id, v.id)
			}
		}
		for _, dTarget := range u.dirTargets() {
			for _, v := range nodes {
				if u.id == v.id || v.isDelete {
					continue
				}
				for _, vt := range v.targets() {
					if isStrictDescendantKey(dTarget, vt) {
						addEdge(u.id, v.id)
						break
					}
				}
			}
		}
		for _, dOrig := range u.dirOrigins() {
			for _, v := range nodes {
				if u.id == v.id {
					continue
				}
				if v.isDelete && isStrictDescendantKey(dOrig, v.targetKey) {
					addEdge(v.id, u.id)
					continue
				}
				if !v.isDelete {
					for _, vo := range v.origins() {
						if isStrictDescendantKey(dOrig, vo) {
							addEdge(v.id, u.id)
							break
						}
					}
				}
			}
		}
		if u.isDelete && u.isDir {
			for _, v := range nodes {
				if u.id == v.id {
					continue
				}
				if v.isDelete && isStrictDescendantKey(u.targetKey, v.targetKey) {
					addEdge(v.id, u.id)
					continue
				}
				if !v.isDelete {
					for _, vo := range v.origins() {
						if isStrictDescendantKey(u.targetKey, vo) {
							addEdge(v.id, u.id)
							break
						}
					}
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

func isStrictDescendantKey(parent, child CanonicalKey) bool {
	if parent.Namespace != child.Namespace || parent.RootID != child.RootID || parent.Branch != child.Branch {
		return false
	}
	if parent.RelPath == "" {
		return child.RelPath != ""
	}
	return strings.HasPrefix(child.RelPath, parent.RelPath+"/")
}
