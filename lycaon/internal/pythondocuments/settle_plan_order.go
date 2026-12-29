package pythondocuments

import (
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

type planGraphNode struct {
	id                     int
	seq                    uint64
	relPath                string
	targetKey              CanonicalKey
	sourceKey              CanonicalKey
	sourceKind             entrySourceKind
	sourceBeforeFolderMove bool
	dependsOnDirTarget     *CanonicalKey
	isDelete               bool
	isDir                  bool
	entry                  *endStateEntry
	deleteItem             *endStateEntry
	cycle                  []*endStateEntry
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

func (n *planGraphNode) dirDeps() []CanonicalKey {
	if len(n.cycle) > 0 {
		var out []CanonicalKey
		for _, e := range n.cycle {
			if e.dependsOnDirTarget != nil {
				out = append(out, *e.dependsOnDirTarget)
			}
		}
		return out
	}
	if n.dependsOnDirTarget != nil {
		return []CanonicalKey{*n.dependsOnDirTarget}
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

func (n *planGraphNode) preMoveOrigins() []CanonicalKey {
	if len(n.cycle) > 0 {
		out := make([]CanonicalKey, 0, len(n.cycle))
		for _, e := range n.cycle {
			if e.sourceKind == entrySourceExplicit && e.sourceBeforeFolderMove {
				out = append(out, e.sourceKey)
			}
		}
		return out
	}
	if n.sourceKind == entrySourceExplicit && n.sourceBeforeFolderMove {
		return []CanonicalKey{n.sourceKey}
	}
	return nil
}

func (n *planGraphNode) dirDiskOrigins() []CanonicalKey {
	if len(n.cycle) > 0 {
		var out []CanonicalKey
		for _, e := range n.cycle {
			if e.kind == nodeDir && e.sourceKind == entrySourceExplicit {
				out = append(out, e.diskOriginKey)
			}
		}
		return out
	}
	if !n.isDelete && n.isDir && n.entry != nil && n.entry.sourceKind == entrySourceExplicit {
		return []CanonicalKey{n.entry.diskOriginKey}
	}
	return nil
}

// folderMoveMap is the single bidirectional mapping between original disk
// slots and their final paths after enclosing folder moves. Sources, removals,
// target versions, and staging names all consult it.
type folderMoveMap struct {
	byOrigin map[CanonicalKey]*endStateEntry
	entries  map[CanonicalKey]*endStateEntry
	deletes  map[CanonicalKey]*endStateEntry
	keyFn    func(pythonruntime.CanonicalTarget) CanonicalKey
}

func newFolderMoveMap(st overlayEndState, keyFn func(pythonruntime.CanonicalTarget) CanonicalKey) folderMoveMap {
	byOrigin := make(map[CanonicalKey]*endStateEntry)
	for _, e := range st.entries {
		if e.kind == nodeDir && e.origin != nil && e.originKey != e.key {
			byOrigin[e.originKey] = e
		}
	}
	return folderMoveMap{
		byOrigin: byOrigin,
		entries:  st.entries,
		deletes:  st.deletes,
		keyFn:    keyFn,
	}
}

// diskToFinal maps an original disk location to where it lies once the moved
// folders above it have moved.
func (fm folderMoveMap) diskToFinal(diskTarget pythonruntime.CanonicalTarget) (pythonruntime.CanonicalTarget, *endStateEntry, bool) {
	k := fm.keyFn(diskTarget)
	rel := cleanRelPath(k.RelPath)
	if rel == "" {
		return diskTarget, nil, false
	}
	cur := rel
	for {
		parent := path.Dir(cur)
		if parent == "." || parent == "" || parent == cur {
			return diskTarget, nil, false
		}
		ancKey := CanonicalKey{
			Namespace: k.Namespace,
			RootID:    k.RootID,
			Branch:    k.Branch,
			RelPath:   parent,
		}
		if dirEntry, ok := fm.byOrigin[ancKey]; ok {
			mapped := dirEntry.target
			mapped.RelPath = joinRelPath(cleanRelPath(mapped.RelPath), strings.TrimPrefix(rel, parent+"/"))
			mapped.DocumentID = ""
			mapped.EntryID = ""
			return mapped, dirEntry, true
		}
		cur = parent
	}
}

// finalToDisk maps a final workspace location back to the original disk
// location whose content arrives there once moved folders above it have moved.
// It returns false when an ancestor folder was created or removed in the plan.
func (fm folderMoveMap) finalToDisk(finalTarget pythonruntime.CanonicalTarget) (pythonruntime.CanonicalTarget, bool) {
	rel := cleanRelPath(finalTarget.RelPath)
	if rel == "" {
		return finalTarget, true
	}
	cur := rel
	for {
		parent := path.Dir(cur)
		if parent == "." || parent == "" || parent == cur {
			return finalTarget, true
		}
		anc := finalTarget
		anc.RelPath = parent
		ancKey := fm.keyFn(anc)
		if entry, ok := fm.entries[ancKey]; ok && entry.kind == nodeDir {
			if entry.created {
				return pythonruntime.CanonicalTarget{}, false
			}
			if entry.origin != nil {
				mapped := *entry.origin
				mapped.RelPath = joinRelPath(cleanRelPath(mapped.RelPath), strings.TrimPrefix(rel, parent+"/"))
				mapped.DocumentID = ""
				mapped.EntryID = ""
				return mapped, true
			}
		}
		if _, isDel := fm.deletes[ancKey]; isDel {
			return pythonruntime.CanonicalTarget{}, false
		}
		cur = parent
	}
}

// resolveMovedOrigins settles once per entry its sourceKind (none, carried
// with folder, or explicit source at step time), before any entry is omitted
// or ordered.
func resolveMovedOrigins(st *overlayEndState, fm folderMoveMap) {
	for k, e := range st.entries {
		if e.origin == nil {
			e.sourceKind = entrySourceNone
			continue
		}
		diskOrig := *e.origin
		diskOrigKey := e.originKey
		finalSlot, ancDir, hasMovedAnc := fm.diskToFinal(diskOrig)
		if !hasMovedAnc {
			if diskOrigKey == e.key {
				if !e.modified && !e.created {
					delete(st.deletes, diskOrigKey)
					delete(st.entries, k)
					continue
				}
				e.sourceKind = entrySourceNone
				continue
			}
			e.sourceKind = entrySourceExplicit
			e.sourcePath = diskOrig
			e.sourceKey = diskOrigKey
			e.diskOrigin = diskOrig
			e.diskOriginKey = diskOrigKey
			e.sourceBeforeFolderMove = true
			continue
		}
		finalKey := fm.keyFn(finalSlot)
		if finalKey == e.key {
			dep := ancDir.key
			e.dependsOnDirTarget = &dep
			e.diskOrigin = diskOrig
			e.diskOriginKey = diskOrigKey
			if !e.modified && !e.created {
				delete(st.deletes, diskOrigKey)
				delete(st.entries, k)
				continue
			}
			e.sourceKind = entrySourceCarriedWithFolder
			continue
		}
		if isStrictDescendantKey(ancDir.key, e.key) {
			dep := ancDir.key
			e.dependsOnDirTarget = &dep
			e.diskOrigin = diskOrig
			e.diskOriginKey = diskOrigKey
			e.sourceKind = entrySourceExplicit
			e.sourcePath = finalSlot
			e.sourceKey = finalKey
			e.sourceBeforeFolderMove = false
			continue
		}
		e.sourceKind = entrySourceExplicit
		e.sourcePath = diskOrig
		e.sourceKey = diskOrigKey
		e.diskOrigin = diskOrig
		e.diskOriginKey = diskOrigKey
		e.sourceBeforeFolderMove = true
	}
}

func targetBaseForEntry(
	fm folderMoveMap,
	e *endStateEntry,
	vacatedByDiskMove map[CanonicalKey]bool,
	deletedBeforeEntry map[CanonicalKey]bool,
	keyFn func(pythonruntime.CanonicalTarget) CanonicalKey,
	origPin func(pythonruntime.CanonicalTarget) DocumentRevision,
) DocumentRevision {
	if vacatedByDiskMove[e.key] || deletedBeforeEntry[e.key] {
		return absentDocumentRevision(e.target)
	}
	if e.sourceKind == entrySourceCarriedWithFolder {
		return origPin(e.diskOrigin)
	}
	hostTarget, ok := fm.finalToDisk(e.target)
	if !ok {
		return absentDocumentRevision(e.target)
	}
	hostKey := keyFn(hostTarget)
	if deletedBeforeEntry[hostKey] || vacatedByDiskMove[hostKey] {
		return absentDocumentRevision(e.target)
	}
	return origPin(hostTarget)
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
			if e.sourceKind != entrySourceExplicit {
				break
			}
			if _, ok := entries[e.sourceKey]; !ok {
				break
			}
			cur = e.sourceKey
		}
		for _, sk := range stack {
			visited[sk] = 2
		}
	}
	return inCycle, cycles
}

func orderCondensedNodes(
	st overlayEndState,
	fm folderMoveMap,
	sortedKeys []CanonicalKey,
	inCycle map[CanonicalKey]bool,
	cycles [][]*endStateEntry,
) ([]*planGraphNode, map[CanonicalKey]bool, error) {
	var nodes []*planGraphNode
	entryNodeByTarget := make(map[CanonicalKey]*planGraphNode)
	subsumedDeletes := make(map[CanonicalKey]bool)
	subsumedDeleteOrigins := make(map[CanonicalKey]bool)

	for _, k := range sortedKeys {
		e := st.entries[k]
		if e.sourceKind == entrySourceCarriedWithFolder ||
			(e.sourceKind == entrySourceExplicit && (inCycle[k] || !st.filled[e.sourceKey] || movesOnDisk(e.kind))) {
			subsumedDeleteOrigins[e.diskOriginKey] = true
		}
		if inCycle[k] {
			continue
		}
		if e.sourceKind == entrySourceExplicit && (!st.filled[e.sourceKey] || movesOnDisk(e.kind)) {
			subsumedDeletes[e.sourceKey] = true
		}
		gn := &planGraphNode{
			id:                     len(nodes),
			seq:                    e.seq,
			relPath:                k.RelPath,
			targetKey:              k,
			sourceKey:              e.sourceKey,
			sourceKind:             e.sourceKind,
			sourceBeforeFolderMove: e.sourceBeforeFolderMove,
			dependsOnDirTarget:     e.dependsOnDirTarget,
			isDir:                  e.kind == nodeDir,
			entry:                  e,
		}
		nodes = append(nodes, gn)
		entryNodeByTarget[k] = gn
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
			entryNodeByTarget[e.key] = gn
		}
	}

	emittedDeletes := make(map[CanonicalKey]bool)
	delKeys := make([]CanonicalKey, 0, len(st.deletes))
	for k, d := range st.deletes {
		if subsumedDeletes[k] || subsumedDeleteOrigins[d.diskOriginKey] {
			continue
		}
		finalSlot, _, _ := fm.diskToFinal(d.diskOrigin)
		finalKey := fm.keyFn(finalSlot)
		if e, ok := st.entries[finalKey]; ok && !inCycle[finalKey] && d.mode&fs.ModeDir == 0 && d.mode&fs.ModeSymlink == 0 && e.kind == nodeFile {
			continue
		}
		delKeys = append(delKeys, k)
		emittedDeletes[k] = true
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
	}

	adj, inDeg := buildCondensedEdges(nodes, entryNodeByTarget)
	ordered, err := kahnTopoSort(nodes, adj, inDeg)
	return ordered, emittedDeletes, err
}

func buildCondensedEdges(nodes []*planGraphNode, entryNodeByTarget map[CanonicalKey]*planGraphNode) ([][]int, []int) {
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
		if u.isDelete {
			if targetNode, ok := entryNodeByTarget[u.targetKey]; ok {
				addEdge(u.id, targetNode.id)
			}
			for _, v := range nodes {
				if u.id == v.id {
					continue
				}
				if u.isDir && v.isDelete && isStrictDescendantKey(u.targetKey, v.targetKey) {
					addEdge(v.id, u.id)
				}
				if !v.isDelete {
					for _, vo := range v.preMoveOrigins() {
						if u.targetKey == vo || (u.isDir && isStrictDescendantKey(u.targetKey, vo)) {
							addEdge(v.id, u.id)
							break
						}
					}
					for _, dirOrig := range v.dirDiskOrigins() {
						if isStrictDescendantKey(dirOrig, u.targetKey) {
							addEdge(u.id, v.id)
							break
						}
					}
				}
			}
			continue
		}

		if len(u.cycle) == 0 && u.sourceKind == entrySourceExplicit {
			if v, ok := entryNodeByTarget[u.sourceKey]; ok {
				addEdge(u.id, v.id)
			}
		}
		for _, dep := range u.dirDeps() {
			if dirNode, ok := entryNodeByTarget[dep]; ok {
				addEdge(dirNode.id, u.id)
			}
		}
		for _, dirOrig := range u.dirDiskOrigins() {
			for _, v := range nodes {
				if u.id == v.id || v.isDelete {
					continue
				}
				for _, vo := range v.preMoveOrigins() {
					if isStrictDescendantKey(dirOrig, vo) {
						addEdge(v.id, u.id)
						break
					}
				}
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
	}
	return adj, inDeg
}

func kahnTopoSort(nodes []*planGraphNode, adj [][]int, inDeg []int) ([]*planGraphNode, error) {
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
		return nil, fmt.Errorf("settlement plan has cyclic dependency among %d remaining operations", len(nodes)-len(ordered))
	}
	return ordered, nil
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
		var base DocumentRevision
		if fromStep < 0 {
			if tm.timesOrigin != nil {
				base = origPin(*tm.timesOrigin)
			} else {
				base = origPin(tm.target)
			}
		}
		steps = append(steps, plannedStep{
			survivingMutation:  tm,
			targetBase:         base,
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
