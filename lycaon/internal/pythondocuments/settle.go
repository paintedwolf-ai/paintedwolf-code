package pythondocuments

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

type survivingMutation struct {
	key              CanonicalKey
	seq              uint64
	node             *overlayNode
	op               string // a pythonruntime workspace operation or "set_times"
	target           pythonruntime.CanonicalTarget
	source           *pythonruntime.CanonicalTarget
	data             []byte
	hasModifiedBytes bool
	mode             fs.FileMode
	isDir            bool
	forceAbsentBase  bool
	baseRevOverride  *DocumentRevision
	targetExisted    bool
	stagingMove      bool
	stagedSource     bool
	afterChild       *int64
	accessTime       *time.Time
	modifyTime       *time.Time
	parentOpID       string
	writeOriginFrame *pythonruntime.DeclaredFrame
	flushCloseFrame  *pythonruntime.DeclaredFrame
}

// Settle publishes surviving net workspace mutations in stable recorded
// mutation order when cleanCompletion is true, or discards all unpublished
// overlay mutations with zero host publication calls when cleanCompletion is
// false.
func (a *OverlayAdapter) Settle(ctx context.Context, cleanCompletion bool) (*pythonruntime.SettlementReport, error) {
	a.mu.Lock()
	mutations := a.collectSurvivingMutationsLocked()
	if !cleanCompletion {
		report := &pythonruntime.SettlementReport{
			CleanCompletion: false,
		}
		for _, m := range mutations {
			report.Discarded = append(report.Discarded, m.target)
		}
		clear(a.overlay)
		a.mu.Unlock()
		return report, nil
	}
	a.mu.Unlock()

	report := &pythonruntime.SettlementReport{
		CleanCompletion: true,
	}
	if a.store == nil || len(mutations) == 0 {
		a.mu.Lock()
		clear(a.overlay)
		a.mu.Unlock()
		return report, nil
	}

	mutations, err := a.planSurvivingMutations(ctx, mutations)
	if err != nil {
		report.CleanCompletion = false
		report.PartialFailure = err
		report.PartialFailureError = err.Error()
		return report, err
	}

	directories := trackDirectoryTimes(a.store, a.pins, mutations)
	settleParentOpID := pythonruntime.ParentOperationID(ctx)
	stagedRevs := make(map[CanonicalKey]DocumentRevision)
	stagedPaths := make(map[CanonicalKey]string)
	for idx, m := range mutations {
		remaining := mutations[idx+1:]
		parents := directories.pendingParents(ctx, m)
		res, baseRev, err := a.publishOne(ctx, m, stagedRevs)
		parentOpID := settleParentOpID
		if parentOpID == "" {
			parentOpID = m.parentOpID
		}
		if err != nil {
			// If a two-step operation (such as a modified-bytes move) committed
			// the destination before failing on source cleanup, record the
			// committed destination change so reported effects match disk state.
			if res.CommittedRevision.HasIdentity() {
				committed := res.CommittedRevision
				partialOp := m.op
				if partialOp == pythonruntime.WorkspaceMove {
					if baseRev.Absent {
						partialOp = pythonruntime.WorkspaceCreate
					} else {
						partialOp = pythonruntime.WorkspaceWrite
					}
				}
				report.Published = append(report.Published, pythonruntime.PublishedChange{
					Target:            m.target,
					Operation:         partialOp,
					BaseRevision:      baseRev.Identity(),
					CommittedRevision: committed.Identity(),
					BytesWritten:      res.BytesWritten,
				})
				a.recordPublication(parentOpID, survivingMutation{
					key:              m.key,
					seq:              m.seq,
					op:               partialOp,
					target:           m.target,
					data:             m.data,
					hasModifiedBytes: m.hasModifiedBytes,
					mode:             m.mode,
					parentOpID:       m.parentOpID,
					writeOriginFrame: m.writeOriginFrame,
					flushCloseFrame:  m.flushCloseFrame,
				}, baseRev, &committed, res.BytesWritten, nil, true)
				if !m.stagingMove && !a.hasPendingMoveSource(remaining, m.key) {
					_ = a.pins.AdvanceAfterCommit(m.target, committed)
				}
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
			err = wrapStagedError(err, stagedPaths)
			report.CleanCompletion = false
			report.PartialFailure = err
			report.PartialFailureError = err.Error()
			a.recordPublication(parentOpID, m, baseRev, nil, 0, conflict, len(report.Published) > 0)
			return report, err
		}

		directories.childCommitted(ctx, parents)
		committed := res.CommittedRevision
		change := pythonruntime.PublishedChange{
			Target:            m.target,
			Operation:         m.op,
			PreviousTarget:    m.source,
			BaseRevision:      baseRev.Identity(),
			CommittedRevision: committed.Identity(),
			BytesWritten:      res.BytesWritten,
		}
		report.Published = append(report.Published, change)
		a.recordPublication(parentOpID, m, baseRev, &committed, res.BytesWritten, nil, false)

		if m.stagingMove {
			stagedRevs[m.key] = committed
			stagedPaths[m.key] = m.target.RelPath
		} else if !a.hasPendingMoveSource(remaining, m.key) {
			if err := a.pins.AdvanceAfterCommit(m.target, committed); err != nil {
				err = wrapStagedError(err, stagedPaths)
				report.CleanCompletion = false
				report.PartialFailure = err
				report.PartialFailureError = err.Error()
				return report, err
			}
		}
		if m.source != nil {
			srcKey := a.canonicalKey(*m.source)
			if m.stagedSource {
				delete(stagedRevs, srcKey)
				delete(stagedPaths, srcKey)
			} else if srcKey != m.key && !a.hasPendingMoveSource(remaining, srcKey) {
				_ = a.pins.AdvanceAfterCommit(*m.source, DocumentRevision{
					RootID: m.source.RootID,
					Branch: m.source.Branch,
					Absent: true,
				})
			}
		}

		// Clear the committed entry from the overlay so continuing contexts
		// observe the committed state fresh.
		a.mu.Lock()
		if !m.stagingMove {
			if cur, ok := a.overlay[m.key]; ok && cur == m.node {
				delete(a.overlay, m.key)
			}
			if m.node != nil {
				for k, n := range a.overlay {
					if n.kind == nodeTombstone && n.movedNode == m.node {
						delete(a.overlay, k)
					}
				}
			}
		}
		if m.source != nil && !m.stagedSource {
			srcKey := a.canonicalKey(*m.source)
			if srcKey != m.key {
				if cur, ok := a.overlay[srcKey]; ok && cur.kind == nodeTombstone {
					delete(a.overlay, srcKey)
				}
			}
		}
		if m.op == pythonruntime.WorkspaceMove && m.isDir && !m.stagingMove {
			for k, n := range a.overlay {
				if !isDescendantKey(k, m.key) {
					continue
				}
				n.mu.Lock()
				staleLazy := n.lazyHostTarget != nil && !n.contentModified && !n.metadataModified && n.originTarget == nil && !n.createdInOverlay
				n.mu.Unlock()
				if staleLazy {
					delete(a.overlay, k)
				}
			}
		}
		a.mu.Unlock()
	}

	return report, nil
}

func (n *overlayNode) timeMutationLocked(key CanonicalKey) (survivingMutation, bool) {
	if n.kind == nodeTombstone || !n.metadataModified || (!n.atimeExplicit && !n.mtimeExplicit) {
		return survivingMutation{}, false
	}
	m := survivingMutation{
		key:              key,
		seq:              n.metadataSeq,
		node:             n,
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

func (a *OverlayAdapter) collectSurvivingMutationsLocked() []survivingMutation {
	// Identify non-tombstone nodes surviving in the overlay so a rename
	// tombstone linked directly to its moved node is skipped even if a parent
	// folder rename later relocates the tombstone.
	survivingNodes := make(map[*overlayNode]bool, len(a.overlay))
	for _, n := range a.overlay {
		if n.kind != nodeTombstone {
			survivingNodes[n] = true
		}
	}

	out := make([]survivingMutation, 0, len(a.overlay))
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
		movedNode := n.movedNode
		replacedMove := n.replacedMove
		relocatedBaseRev := n.relocatedBaseRev
		modified := n.contentModified
		seq := n.mutationSeq
		times, setTimes := n.timeMutationLocked(k)
		parentOpID := n.parentOpID
		created := n.createdInOverlay
		modeExplicit := n.modeExplicit
		wFrame := n.writeOriginFrame
		fcFrame := n.flushCloseFrame
		n.mu.Unlock()

		switch kind {
		case nodeTombstone:
			if movedNode != nil && survivingNodes[movedNode] {
				continue
			}
			out = append(out, survivingMutation{
				key:              k,
				seq:              seq,
				node:             n,
				op:               pythonruntime.WorkspaceDelete,
				target:           target,
				isDir:            mode&fs.ModeDir != 0,
				parentOpID:       parentOpID,
				writeOriginFrame: wFrame,
				flushCloseFrame:  fcFrame,
			})
		case nodeDir:
			if origin != nil {
				src := *origin
				out = append(out, survivingMutation{
					key:              k,
					seq:              seq,
					node:             n,
					op:               pythonruntime.WorkspaceMove,
					target:           target,
					source:           &src,
					mode:             mode,
					isDir:            true,
					targetExisted:    !a.pins.pinnedBase(target).Absent,
					parentOpID:       parentOpID,
					writeOriginFrame: wFrame,
					flushCloseFrame:  fcFrame,
				})
			} else if created {
				mkdirMode := fs.FileMode(0)
				if modeExplicit {
					mkdirMode = mode.Perm()
				}
				forceAbsent := replacedMove != nil && survivingNodes[replacedMove]
				out = append(out, survivingMutation{
					key:              k,
					seq:              seq,
					node:             n,
					op:               pythonruntime.WorkspaceMkdir,
					target:           target,
					mode:             mkdirMode,
					isDir:            true,
					forceAbsentBase:  forceAbsent,
					parentOpID:       parentOpID,
					writeOriginFrame: wFrame,
					flushCloseFrame:  fcFrame,
				})
			}
		case nodeFile, nodeSymlink:
			if origin != nil {
				src := *origin
				out = append(out, survivingMutation{
					key:              k,
					seq:              seq,
					node:             n,
					op:               pythonruntime.WorkspaceMove,
					target:           target,
					source:           &src,
					data:             data,
					hasModifiedBytes: modified,
					mode:             mode,
					parentOpID:       parentOpID,
					writeOriginFrame: wFrame,
					flushCloseFrame:  fcFrame,
				})
			} else if modified || created {
				forceAbsent := replacedMove != nil && survivingNodes[replacedMove]
				op := pythonruntime.WorkspaceWrite
				if forceAbsent {
					op = pythonruntime.WorkspaceCreate
				} else if pin, ok := a.pins.Get(target); ok && pin.BaseRevision.Absent {
					op = pythonruntime.WorkspaceCreate
				}
				out = append(out, survivingMutation{
					key:              k,
					seq:              seq,
					node:             n,
					op:               op,
					target:           target,
					data:             data,
					hasModifiedBytes: true,
					mode:             mode,
					forceAbsentBase:  forceAbsent,
					baseRevOverride:  relocatedBaseRev,
					parentOpID:       parentOpID,
					writeOriginFrame: wFrame,
					flushCloseFrame:  fcFrame,
				})
			}
		}
		if setTimes {
			out = append(out, times)
		}
	}

	sort.Slice(out, func(i, j int) bool { return mutationLess(out[i], out[j]) })
	return out
}

func mutationLess(a, b survivingMutation) bool {
	if a.directoryTimes() != b.directoryTimes() {
		return b.directoryTimes()
	}
	if a.seq != b.seq {
		return a.seq < b.seq
	}
	return a.key.RelPath < b.key.RelPath
}

// orderSurvivingMutations derives ordering edges directly from each mutation's
// source and target: whatever writes to, moves to, creates, or deletes a place
// comes after the surviving move whose source is that place (and moves out of a
// directory come before renaming or deleting that directory). If a cycle exists
// among moves, it returns the index in `in` of a move on the cycle.
func orderSurvivingMutations(in []survivingMutation, canonicalKey func(pythonruntime.CanonicalTarget) CanonicalKey) ([]survivingMutation, int) {
	n := len(in)
	if n <= 1 {
		return in, -1
	}
	primaryByNode := make(map[*overlayNode]int, n)
	srcKeys := make([]CanonicalKey, n)
	hasSrc := make([]bool, n)
	vacatedByMove := make(map[CanonicalKey]bool, n)
	for i, m := range in {
		if m.node != nil && m.op != "set_times" && !m.stagingMove {
			primaryByNode[m.node] = i
		}
		if m.source != nil {
			srcKeys[i] = canonicalKey(*m.source)
			hasSrc[i] = true
			if m.op == pythonruntime.WorkspaceMove && !m.stagedSource {
				vacatedByMove[srcKeys[i]] = true
			}
		}
	}
	edges := make([][]int, n)
	revEdges := make([][]int, n)
	inDeg := make([]int, n)
	seenEdge := make(map[[2]int]bool)
	addEdge := func(from, to int) {
		if from == to {
			return
		}
		key := [2]int{from, to}
		if seenEdge[key] {
			return
		}
		seenEdge[key] = true
		edges[from] = append(edges[from], to)
		revEdges[to] = append(revEdges[to], from)
		inDeg[to]++
	}
	for i, m := range in {
		if m.op == "set_times" {
			if m.node != nil {
				if primIdx, ok := primaryByNode[m.node]; ok {
					addEdge(primIdx, i)
				}
			}
			for j, other := range in {
				if other.op == pythonruntime.WorkspaceMove && other.isDir && !other.stagingMove && isDescendantKey(m.key, other.key) {
					addEdge(j, i)
				}
			}
			continue
		}
		if m.op == pythonruntime.WorkspaceMove && hasSrc[i] {
			srcI := srcKeys[i]
			for j, other := range in {
				if i == j || other.op == "set_times" {
					continue
				}
				if !m.stagedSource {
					// Whatever writes to, moves to, creates, mkdirs, or deletes srcI
					// must run after the move that vacates srcI.
					if other.key == srcI {
						addEdge(i, j)
					}
					// Any mutation creating/writing/moving under a moved directory's
					// vacated source path comes after the directory move.
					if m.isDir && isDescendantKey(other.key, srcI) {
						addEdge(i, j)
					}
					// Moving out of a directory must happen before deleting that
					// ancestor directory, or before replacing a directory that
					// already stood at other.key. When other moves a directory
					// into a destination where srcI only exists after the move,
					// the directory move must run first.
					if isDescendantKey(srcI, other.key) {
						if other.op == pythonruntime.WorkspaceDelete {
							addEdge(i, j)
						} else if other.op == pythonruntime.WorkspaceMove && other.isDir && !other.stagingMove {
							if other.targetExisted && !vacatedByMove[other.key] && !isDescendantKey(m.key, other.key) {
								addEdge(i, j)
							} else {
								addEdge(j, i)
							}
						}
					}
					// Moving out of a directory must happen before renaming that directory.
					if other.op == pythonruntime.WorkspaceMove && other.isDir && hasSrc[j] && isDescendantKey(srcI, srcKeys[j]) {
						addEdge(i, j)
					}
				}
				// Mutations under a moved directory's destination come after the move.
				if m.isDir && !m.stagingMove && isDescendantKey(other.key, m.key) {
					addEdge(i, j)
				}
			}
		}
		if m.op == pythonruntime.WorkspaceMkdir {
			for j, other := range in {
				if i != j && other.op != "set_times" && isDescendantKey(other.key, m.key) {
					addEdge(i, j)
				}
			}
		}
		if m.stagingMove {
			for j, other := range in {
				if i != j && other.stagedSource && hasSrc[j] && srcKeys[j] == m.key {
					addEdge(i, j)
				}
			}
		}
	}

	out := make([]survivingMutation, 0, n)
	done := make([]bool, n)
	for len(out) < n {
		best := -1
		for i := 0; i < n; i++ {
			if done[i] || inDeg[i] != 0 {
				continue
			}
			if best == -1 || mutationLess(in[i], in[best]) {
				best = i
			}
		}
		if best == -1 {
			// Cycle detected among remaining !done nodes; find a WorkspaceMove on it.
			start := -1
			for i := 0; i < n; i++ {
				if !done[i] && in[i].op == pythonruntime.WorkspaceMove && !in[i].stagingMove {
					if start == -1 || mutationLess(in[i], in[start]) {
						start = i
					}
				}
			}
			if start == -1 {
				for i := 0; i < n; i++ {
					if !done[i] {
						start = i
						break
					}
				}
			}
			visited := make(map[int]int)
			trail := make([]int, 0, n)
			cur := start
			cycleMove := -1
			for {
				if pos, ok := visited[cur]; ok {
					for _, idx := range trail[pos:] {
						if in[idx].op == pythonruntime.WorkspaceMove && !in[idx].stagingMove {
							if cycleMove == -1 || mutationLess(in[idx], in[cycleMove]) {
								cycleMove = idx
							}
						}
					}
					break
				}
				visited[cur] = len(trail)
				trail = append(trail, cur)
				next := -1
				for _, prev := range revEdges[cur] {
					if !done[prev] {
						next = prev
						break
					}
				}
				if next == -1 {
					break
				}
				cur = next
			}
			if cycleMove == -1 {
				cycleMove = start
			}
			return nil, cycleMove
		}
		done[best] = true
		out = append(out, in[best])
		for _, next := range edges[best] {
			inDeg[next]--
		}
	}
	return out, -1
}

func (a *OverlayAdapter) planSurvivingMutations(ctx context.Context, in []survivingMutation) ([]survivingMutation, error) {
	plan := append([]survivingMutation(nil), in...)
	usedKeys := make(map[CanonicalKey]bool, len(plan)*2)
	for _, m := range plan {
		usedKeys[m.key] = true
		if m.source != nil {
			usedKeys[a.canonicalKey(*m.source)] = true
		}
	}
	maxSplits := len(plan) + 1
	for range maxSplits {
		ordered, cycleIdx := orderSurvivingMutations(plan, a.canonicalKey)
		if cycleIdx == -1 {
			return ordered, nil
		}
		m := plan[cycleIdx]
		if m.op != pythonruntime.WorkspaceMove || m.source == nil {
			return nil, fmt.Errorf("cannot order cyclic workspace mutations involving %s", m.target.RelPath)
		}
		tempTarget, tempKey, err := a.pickFreeStagingTarget(ctx, *m.source, usedKeys)
		if err != nil {
			return nil, err
		}
		usedKeys[tempKey] = true
		srcCopy := *m.source
		stageMove := survivingMutation{
			key:              tempKey,
			seq:              m.seq,
			op:               pythonruntime.WorkspaceMove,
			target:           tempTarget,
			source:           &srcCopy,
			mode:             m.mode,
			isDir:            m.isDir,
			forceAbsentBase:  true,
			stagingMove:      true,
			parentOpID:       m.parentOpID,
			writeOriginFrame: m.writeOriginFrame,
			flushCloseFrame:  m.flushCloseFrame,
		}
		tempSrcCopy := tempTarget
		finalMove := m
		finalMove.source = &tempSrcCopy
		finalMove.stagedSource = true
		plan[cycleIdx] = finalMove
		plan = append(plan, stageMove)
	}
	return nil, errors.New("could not break cyclic workspace move dependencies")
}

func (a *OverlayAdapter) pickFreeStagingTarget(ctx context.Context, src pythonruntime.CanonicalTarget, usedKeys map[CanonicalKey]bool) (pythonruntime.CanonicalTarget, CanonicalKey, error) {
	dir := path.Dir(cleanRelPath(src.RelPath))
	base := path.Base(cleanRelPath(src.RelPath))
	if base == "" || base == "." || base == "/" {
		base = "entry"
	}
	for attempt := 1; attempt <= 1000; attempt++ {
		name := ".pw-swap-" + base + "-" + strconv.Itoa(attempt)
		rel := name
		if dir != "" && dir != "." {
			rel = dir + "/" + name
		}
		cand := src
		cand.RelPath = rel
		key := a.canonicalKey(cand)
		if usedKeys[key] {
			continue
		}
		if a.store != nil {
			_, errno := a.store.StatDocument(ctx, cand)
			if errno == pythonruntime.ErrnoSuccess {
				continue
			}
			if errno != pythonruntime.ErrnoENOENT {
				return pythonruntime.CanonicalTarget{}, CanonicalKey{}, fmt.Errorf("probe staging path %s: %v", cand.RelPath, errno)
			}
		}
		return cand, key, nil
	}
	return pythonruntime.CanonicalTarget{}, CanonicalKey{}, fmt.Errorf("no free hidden staging name in %s for %s", dir, src.RelPath)
}

func (a *OverlayAdapter) hasPendingMoveSource(remaining []survivingMutation, key CanonicalKey) bool {
	for _, rem := range remaining {
		if rem.op == pythonruntime.WorkspaceMove && rem.source != nil && !rem.stagedSource && a.canonicalKey(*rem.source) == key {
			return true
		}
	}
	return false
}

func wrapStagedError(err error, stagedPaths map[CanonicalKey]string) error {
	if err == nil || len(stagedPaths) == 0 {
		return err
	}
	paths := make([]string, 0, len(stagedPaths))
	for _, p := range stagedPaths {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return fmt.Errorf("%w (staged swap file remains at %s)", err, strings.Join(paths, ", "))
}

func (t *RevisionPinTable) pinnedBase(target pythonruntime.CanonicalTarget) DocumentRevision {
	if pin, ok := t.Get(target); ok {
		return pin.BaseRevision
	}
	return absentDocumentRevision(target)
}

func (a *OverlayAdapter) publishOne(ctx context.Context, m survivingMutation, stagedRevs map[CanonicalKey]DocumentRevision) (PublishResult, DocumentRevision, error) {
	baseRev := a.pins.pinnedBase(m.target)
	if m.baseRevOverride != nil {
		baseRev = *m.baseRevOverride
	}
	if m.forceAbsentBase {
		baseRev = absentDocumentRevision(m.target)
	}
	if m.afterChild != nil {
		baseRev.ModTimeUnixNano = *m.afterChild
	}
	switch m.op {
	case pythonruntime.WorkspaceCreate, pythonruntime.WorkspaceWrite:
		res, err := a.store.PublishWrite(ctx, PublishWriteRequest{
			Target:       m.target,
			BaseRevision: baseRev,
			Bytes:        m.data,
			Mode:         m.mode,
			Create:       m.op == pythonruntime.WorkspaceCreate,
		})
		return res, baseRev, err
	case pythonruntime.WorkspaceDelete:
		res, err := a.store.PublishDelete(ctx, PublishDeleteRequest{
			Target:       m.target,
			BaseRevision: baseRev,
			IsDir:        m.isDir,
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
		srcBase := a.pins.pinnedBase(*m.source)
		if m.stagedSource {
			if rev, ok := stagedRevs[a.canonicalKey(*m.source)]; ok {
				srcBase = rev
			}
		}
		res, err := a.store.PublishMove(ctx, PublishMoveRequest{
			Source:             *m.source,
			SourceBaseRevision: srcBase,
			Target:             m.target,
			TargetBaseRevision: baseRev,
			HasModifiedBytes:   m.hasModifiedBytes,
			Bytes:              m.data,
			Mode:               m.mode,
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
