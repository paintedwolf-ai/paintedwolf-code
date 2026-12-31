package pythondocuments

import (
	"io/fs"
	"sort"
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
	op               string // a pythonruntime workspace operation or opSetTimes
	target           pythonruntime.CanonicalTarget
	source           *pythonruntime.CanonicalTarget
	data             []byte
	hasModifiedBytes bool
	mode             fs.FileMode
	isDir            bool
	accessTime       *time.Time
	modifyTime       *time.Time
	parentOpID       string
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

func (m survivingMutation) directoryTimes() bool {
	return m.isDir && m.op == opSetTimes
}

func (n *overlayNode) timeMutationLocked(key CanonicalKey) (survivingMutation, bool) {
	if n.kind == nodeTombstone || !n.metadataModified || (!n.atimeExplicit && !n.mtimeExplicit) {
		return survivingMutation{}, false
	}
	m := survivingMutation{
		key:              key,
		seq:              n.metadataSeq,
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

func (a *OverlayAdapter) collectSurvivingMutationsLocked() []survivingMutation {
	// Identify host source paths subsumed by a surviving move so we do not
	// emit a redundant delete alongside PublishMove.
	subsumedSources := make(map[CanonicalKey]bool)
	for _, n := range a.overlay {
		if n.kind != nodeTombstone && n.originTarget != nil {
			subsumedSources[a.canonicalKey(*n.originTarget)] = true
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
