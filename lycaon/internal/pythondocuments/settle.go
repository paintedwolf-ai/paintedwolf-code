package pythondocuments

import (
	"context"
	"errors"
	"io/fs"
	"time"

	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

type survivingMutation struct {
	key              CanonicalKey
	seq              uint64
	node             *overlayNode
	afterNodes       []*overlayNode
	op               string // a pythonruntime workspace operation or "set_times"
	target           pythonruntime.CanonicalTarget
	source           *pythonruntime.CanonicalTarget
	data             []byte
	hasModifiedBytes bool
	mode             fs.FileMode
	isDir            bool
	forceAbsentBase  bool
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

	directories := trackDirectoryTimes(a.store, a.pins, mutations)
	settleParentOpID := pythonruntime.ParentOperationID(ctx)
	for _, m := range mutations {
		parents := directories.pendingParents(ctx, m)
		res, baseRev, err := a.publishOne(ctx, m)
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

		// Clear the committed entry from the overlay so continuing contexts
		// observe the committed state fresh.
		a.mu.Lock()
		delete(a.overlay, m.key)
		if m.source != nil {
			delete(a.overlay, a.canonicalKey(*m.source))
		}
		if m.op == pythonruntime.WorkspaceMove && m.isDir {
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
		afterNodes := append([]*overlayNode(nil), n.afterNodes...)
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
				afterNodes:       afterNodes,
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
					afterNodes:       afterNodes,
					op:               pythonruntime.WorkspaceMove,
					target:           target,
					source:           &src,
					mode:             mode,
					isDir:            true,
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
					afterNodes:       afterNodes,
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
					afterNodes:       afterNodes,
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
					afterNodes:       afterNodes,
					op:               op,
					target:           target,
					data:             data,
					hasModifiedBytes: true,
					mode:             mode,
					forceAbsentBase:  forceAbsent,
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

	return orderSurvivingMutations(out)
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

// orderSurvivingMutations orders mutations by recorded move dependencies first
// and falls back to (non-dir-times, sequence, relpath) among ready items.
func orderSurvivingMutations(in []survivingMutation) []survivingMutation {
	n := len(in)
	if n <= 1 {
		return in
	}
	primaryByNode := make(map[*overlayNode]int, n)
	for i, m := range in {
		if m.node != nil && m.op != "set_times" {
			primaryByNode[m.node] = i
		}
	}
	edges := make([][]int, n)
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
		inDeg[to]++
	}
	for i, m := range in {
		for _, dep := range m.afterNodes {
			if depIdx, ok := primaryByNode[dep]; ok {
				addEdge(depIdx, i)
			}
		}
		if m.op == "set_times" && m.node != nil {
			if primIdx, ok := primaryByNode[m.node]; ok {
				addEdge(primIdx, i)
			}
			for j, other := range in {
				if other.op == pythonruntime.WorkspaceMove && other.isDir && isDescendantKey(m.key, other.key) {
					addEdge(j, i)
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
			// Fallback if a cycle ever occurred: pick lowest remaining by natural order.
			for i := 0; i < n; i++ {
				if done[i] {
					continue
				}
				if best == -1 || mutationLess(in[i], in[best]) {
					best = i
				}
			}
		}
		done[best] = true
		out = append(out, in[best])
		for _, next := range edges[best] {
			inDeg[next]--
		}
	}
	return out
}

func (t *RevisionPinTable) pinnedBase(target pythonruntime.CanonicalTarget) DocumentRevision {
	if pin, ok := t.Get(target); ok {
		return pin.BaseRevision
	}
	return absentDocumentRevision(target)
}

func (a *OverlayAdapter) publishOne(ctx context.Context, m survivingMutation) (PublishResult, DocumentRevision, error) {
	baseRev := a.pins.pinnedBase(m.target)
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
