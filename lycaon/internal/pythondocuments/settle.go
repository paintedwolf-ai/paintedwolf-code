package pythondocuments

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

// opSetTimes is the settlement step that applies explicit file times.
const opSetTimes = "set_times"

type survivingMutation struct {
	key              CanonicalKey
	seq              uint64
	node             *overlayNode
	op               string // a pythonruntime workspace operation or opSetTimes
	target           pythonruntime.CanonicalTarget
	source           *pythonruntime.CanonicalTarget
	data             []byte
	hasModifiedBytes bool
	mode             fs.FileMode
	isDir            bool
	entry               *planEntry
	replaces            *planEntry
	parents             []parentFolder
	stagingMove         bool
	stagedSource        bool
	afterChild          *int64
	accessTime          *time.Time
	modifyTime          *time.Time
	parentOpID          string
	writeOriginFrame    *pythonruntime.DeclaredFrame
	flushCloseFrame     *pythonruntime.DeclaredFrame
	origin              evidence.ExternalContent
	originTracked       bool
	preservedOriginPath string
}

// Discard drops every staged change and names the entries they concerned.
func (a *OverlayAdapter) Discard() *pythonruntime.SettlementReport {
	a.mu.Lock()
	defer a.mu.Unlock()
	report := &pythonruntime.SettlementReport{}
	for _, m := range a.collectSurvivingMutationsLocked() {
		report.Discarded = append(report.Discarded, m.target)
	}
	clear(a.overlay)
	a.removed = nil
	return report
}

// landedOperation names what a failed step did change. A move that wrote its
// destination but kept its source created or wrote that destination.
func landedOperation(op string, base DocumentRevision) string {
	switch {
	case op != pythonruntime.WorkspaceMove:
		return op
	case base.Absent:
		return pythonruntime.WorkspaceCreate
	default:
		return pythonruntime.WorkspaceWrite
	}
}

// Settle publishes surviving workspace changes when cleanCompletion is true,
// or discards unpublished overlay state on failure, stop, or trap.
func (a *OverlayAdapter) Settle(ctx context.Context, cleanCompletion bool) (*pythonruntime.SettlementReport, error) {
	a.mu.Lock()
	mutations, err := a.planSettlementLocked(ctx)
	if !cleanCompletion {
		report := &pythonruntime.SettlementReport{
			CleanCompletion: false,
		}
		report.Discarded = changedTargets(mutations)
		clear(a.overlay)
		a.removed = nil
		a.mu.Unlock()
		return report, nil
	}
	a.mu.Unlock()

	report := &pythonruntime.SettlementReport{
		CleanCompletion: true,
	}
	fail := func(err error) (*pythonruntime.SettlementReport, error) {
		report.CleanCompletion = false
		report.PartialFailure = err
		report.PartialFailureError = err.Error()
		return report, err
	}
	if err != nil {
		report.Unsaved = changedTargets(mutations)
		return fail(err)
	}
	if a.store == nil {
		mutations = nil
	}

	s := &settlement{a: a, revisions: make(map[*planEntry]DocumentRevision), staged: make(map[*planEntry]string)}
	directories := trackDirectoryTimes(a.store, s.revision, mutations)
	settleParentOpID := pythonruntime.ParentOperationID(ctx)
	for i, m := range mutations {
		parents := directories.pendingParents(ctx, m)
		res, baseRev, err := s.publish(ctx, m)
		parentOpID := settleParentOpID
		if parentOpID == "" {
			parentOpID = m.parentOpID
		}
		if err != nil {
			report.Unsaved = changedTargets(mutations[i:])
			// If a two-step operation (such as a modified-bytes move) committed
			// the destination before failing on source cleanup, record the
			// committed destination change so reported effects match disk state.
			if res.CommittedRevision.HasIdentity() {
				committed := res.CommittedRevision
				report.Unsaved = changedTargets(mutations[i+1:])
				partial := m
				partial.source, partial.parents = nil, nil
				if partial.op == pythonruntime.WorkspaceMove {
					partial.op = pythonruntime.WorkspaceWrite
					if baseRev.Absent {
						partial.op = pythonruntime.WorkspaceCreate
					}
				}
				report.Published = append(report.Published, pythonruntime.PublishedChange{
					Target:            m.target,
					Operation:         partial.op,
					BaseRevision:      baseRev.Identity(),
					CommittedRevision: committed.Identity(),
					BytesWritten:      res.BytesWritten,
				})
				a.recordPublication(parentOpID, partial, baseRev, &committed, res.BytesWritten, nil, true)
				s.commit(partial, committed)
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
			a.recordPublication(parentOpID, m, baseRev, nil, 0, conflict, len(report.Published) > 0)
			s.finish(false)
			return fail(s.wrapStaged(err))
		}

		directories.childCommitted(ctx, parents)
		committed := res.CommittedRevision
		report.Published = append(report.Published, pythonruntime.PublishedChange{
			Target:            m.target,
			Operation:         m.op,
			PreviousTarget:    m.source,
			BaseRevision:      baseRev.Identity(),
			CommittedRevision: committed.Identity(),
			BytesWritten:      res.BytesWritten,
		})
		a.recordPublication(parentOpID, m, baseRev, &committed, res.BytesWritten, nil, false)
		s.commit(m, committed)
		if !m.stagingMove && !committed.HasIdentity() {
			s.finish(false)
			report.Unsaved = changedTargets(mutations[i+1:])
			return fail(s.wrapStaged(errors.New("cannot advance revision pin without authoritative committed revision identity")))
		}
	}
	s.finish(true)
	return report, nil
}

// changedTargets names what the mutations change, without the host's own
// staging steps.
func changedTargets(mutations []survivingMutation) []pythonruntime.CanonicalTarget {
	var out []pythonruntime.CanonicalTarget
	for _, m := range mutations {
		if !m.stagingMove {
			out = append(out, m.target)
		}
	}
	return out
}

// settlement carries the committed state of one Settle call.
type settlement struct {
	a         *OverlayAdapter
	revisions map[*planEntry]DocumentRevision
	committed []committedMutation
	staged    map[*planEntry]string
}

type committedMutation struct {
	survivingMutation
	revision DocumentRevision
}

// revision is the state of e that the next publication expects: what the last
// one left, or what the program found where e stood when it began.
func (s *settlement) revision(e *planEntry) DocumentRevision {
	if rev, ok := s.revisions[e]; ok {
		return rev
	}
	if e.host == nil {
		return absentDocumentRevision(e.final)
	}
	if rev, ok := s.a.pins.pinnedBase(*e.host); ok {
		return rev
	}
	return absentDocumentRevision(*e.host)
}

func (s *settlement) commit(m survivingMutation, committed DocumentRevision) {
	s.revisions[m.entry] = committed
	s.committed = append(s.committed, committedMutation{m, committed})
	if m.stagingMove {
		s.staged[m.entry] = m.target.RelPath
	} else if m.stagedSource && m.source != nil {
		delete(s.staged, m.entry)
	}
}

func (s *settlement) wrapStaged(err error) error {
	if len(s.staged) == 0 {
		return err
	}
	paths := make([]string, 0, len(s.staged))
	for _, p := range s.staged {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return fmt.Errorf("%w (staged swap file remains at %s)", err, strings.Join(paths, ", "))
}

// finish makes the committed state the one that a continuing context starts
// from: pins of places describe the host as it is now.
func (s *settlement) finish(complete bool) {
	a := s.a
	gone := make(map[*overlayNode]bool, len(s.committed))
	for _, m := range s.committed {
		if m.source != nil && !m.stagedSource {
			a.pins.rebase(*m.source, absentDocumentRevision(*m.source))
		}
		if m.op == pythonruntime.WorkspaceMove && m.isDir {
			a.pins.dropUnder(*m.source)
			a.pins.dropUnder(m.target)
		}
		if m.stagingMove {
			continue
		}
		a.pins.rebase(m.target, m.revision)
		gone[m.entry.node] = true
		if m.replaces != nil {
			gone[m.replaces.node] = true
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, n := range a.overlay {
		inPlace := n.kind != nodeTombstone && n.host != nil && n.lazyHostTarget == nil && !n.materialized && a.mounts.canonicalKey(*n.host) == k
		if gone[n] || complete && !inPlace {
			delete(a.overlay, k)
		}
	}
	a.removed = slices.DeleteFunc(a.removed, func(n *overlayNode) bool { return complete || gone[n] })
}

func (n *overlayNode) timeMutationLocked(key CanonicalKey) (survivingMutation, bool) {
	if n.kind == nodeTombstone || !n.metadataModified || (!n.atimeExplicit && !n.mtimeExplicit) {
		return survivingMutation{}, false
	}
	m := survivingMutation{
		key:              key,
		seq:              n.metadataSeq,
		node:             n,
		op:               opSetTimes,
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

func (s *settlement) publish(ctx context.Context, m survivingMutation) (PublishResult, DocumentRevision, error) {
	a := s.a
	var (
		originContent       evidence.ExternalContent
		originTracked       bool
		preservedOriginPath string
	)
	if m.node != nil {
		m.node.mu.Lock()
		originContent = m.node.origin.Clone()
		originTracked = m.node.originTracked
		if m.node.keptHostContent && m.node.hostPath != "" {
			preservedOriginPath = m.node.hostPath
		}
		m.node.mu.Unlock()
	}
	var baseRev DocumentRevision
	switch {
	case m.replaces != nil:
		baseRev = s.revision(m.replaces)
	case m.entry.host != nil && m.op != pythonruntime.WorkspaceMove || m.op == "set_times":
		baseRev = s.revision(m.entry)
	default:
		baseRev = absentDocumentRevision(m.target)
	}
	if m.afterChild != nil {
		baseRev.ModTimeUnixNano = *m.afterChild
	}
	switch m.op {
	case pythonruntime.WorkspaceCreate, pythonruntime.WorkspaceWrite:
		res, err := a.store.PublishWrite(ctx, PublishWriteRequest{
			Target:              m.target,
			BaseRevision:        baseRev,
			Bytes:               m.data,
			Mode:                m.mode,
			Create:              baseRev.Absent,
			OriginExternal:      originContent.Held,
			OriginURLs:          originContent.URLs,
			HasOriginURLs:       originTracked,
			PreservedOriginPath: preservedOriginPath,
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
		res, err := a.store.PublishMove(ctx, PublishMoveRequest{
			Source:              *m.source,
			SourceBaseRevision:  s.revision(m.entry),
			Target:              m.target,
			TargetBaseRevision:  baseRev,
			HasModifiedBytes:    m.hasModifiedBytes,
			Bytes:               m.data,
			Mode:                m.mode,
			OriginExternal:      originContent.Held,
			OriginURLs:          originContent.URLs,
			HasOriginURLs:       originTracked,
			PreservedOriginPath: preservedOriginPath,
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

func (a *OverlayAdapter) collectSurvivingMutationsLocked() []survivingMutation {
	// Identify host source paths subsumed by a surviving move so we do not
	// emit a redundant delete alongside PublishMove.
	subsumedSources := make(map[CanonicalKey]bool)
	for _, n := range a.overlay {
		if n.kind != nodeTombstone && n.originTarget != nil {
			subsumedSources[a.mounts.canonicalKey(*n.originTarget)] = true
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
		var data []byte
		if n.contentModified || n.createdInOverlay {
			data = append([]byte(nil), n.data...)
		}
		mode := n.mode
		origin := n.originTarget
		modified := n.contentModified
		seq := n.mutationSeq
		times, setTimes := n.timeMutationLocked(k)
		parentOpID := n.parentOpID
		created := n.createdInOverlay
		wFrame := n.writeOriginFrame
		fcFrame := n.flushCloseFrame
		originContent := n.origin.Clone()
		originTracked := n.originTracked
		var preservedOriginPath string
		if n.keptHostContent && n.hostPath != "" {
			preservedOriginPath = n.hostPath
		}
		n.mu.Unlock()

		switch kind {
		case nodeTombstone:
			if subsumedSources[k] {
				continue
			}
			out = append(out, survivingMutation{
				key:              k,
				seq:              seq,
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
				out = append(out, survivingMutation{
					key:              k,
					seq:              seq,
					op:               pythonruntime.WorkspaceMkdir,
					target:           target,
					mode:             mode,
					isDir:            true,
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
					op:               pythonruntime.WorkspaceMove,
					target:           target,
					source:           &src,
					data:             data,
					hasModifiedBytes: modified,
					mode:             mode,
					parentOpID:          parentOpID,
					writeOriginFrame:    wFrame,
					flushCloseFrame:     fcFrame,
					origin:              originContent,
					originTracked:       originTracked,
					preservedOriginPath: preservedOriginPath,
				})
			} else if modified || created {
				op := pythonruntime.WorkspaceWrite
				if pin, ok := a.pins.Get(target); ok && pin.BaseRevision.Absent {
					op = pythonruntime.WorkspaceCreate
				}
				out = append(out, survivingMutation{
					key:                 k,
					seq:                 seq,
					op:                  op,
					target:              target,
					data:                data,
					hasModifiedBytes:    true,
					mode:                mode,
					parentOpID:          parentOpID,
					writeOriginFrame:    wFrame,
					flushCloseFrame:     fcFrame,
					origin:              originContent,
					originTracked:       originTracked,
					preservedOriginPath: preservedOriginPath,
				})
			}
		}
		if setTimes {
			out = append(out, times)
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].directoryTimes() != out[j].directoryTimes() {
			return out[j].directoryTimes()
		}
		if out[i].seq != out[j].seq {
			return out[i].seq < out[j].seq
		}
		return out[i].key.RelPath < out[j].key.RelPath
	})
	return out
}

func (t *RevisionPinTable) pinnedBase(target pythonruntime.CanonicalTarget) (DocumentRevision, bool) {
	if pin, ok := t.Get(target); ok {
		return pin.BaseRevision, true
	}
	return DocumentRevision{}, false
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
