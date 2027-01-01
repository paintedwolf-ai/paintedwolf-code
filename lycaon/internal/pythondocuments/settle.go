package pythondocuments

import (
	"context"
	"io/fs"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

// opSetTimes is the settlement step that applies explicit file times.
const opSetTimes = "set_times"

type survivingMutation struct {
	key                 CanonicalKey // orders explicit times that have one seq
	seq                 uint64
	op                  string // a pythonruntime workspace operation or opSetTimes
	target              pythonruntime.CanonicalTarget
	source              *pythonruntime.CanonicalTarget
	data                []byte
	hasModifiedBytes    bool
	mode                fs.FileMode
	isDir               bool
	entry               *planEntry
	replaces            *planEntry
	stagingMove         bool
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
	report.Discarded = changedTargets(a.collectSurvivingMutationsLocked())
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
	mutations, err := a.planSettlementLocked(context.Background())
	if err != nil {
		return nil
	}
	return mutations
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
