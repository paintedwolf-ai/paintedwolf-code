package tools

import (
	"bytes"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/pkg/api"
)

// RecordSourceWrite snapshots a committed mutation before its producer releases
// the input buffers. Keep nil (unknown) distinct from a known empty revision.
func (o *ToolInvocationOut) RecordSourceWrite(invocationID string, write guidance.SourceNavCommittedWrite) {
	if !o.reserveSourceWrite(write) {
		return
	}
	write.BeforeBytes = bytes.Clone(write.BeforeBytes)
	write.AfterBytes = bytes.Clone(write.AfterBytes)
	nav := &o.Facts.SourceNav
	if nav.InvocationID == "" {
		nav.InvocationID = invocationID
	}
	nav.Writes = append(nav.Writes, write)
}

// DiscardSourceWrites permanently suppresses this program's optional write
// advice. An incomplete chain could describe a superseded intermediate state.
func (o *ToolInvocationOut) DiscardSourceWrites() {
	o.sourceWritesIncomplete = true
	o.Facts.SourceNav.Writes = nil
}

func (o *ToolInvocationOut) reserveSourceWrite(write guidance.SourceNavCommittedWrite) bool {
	if o.sourceWritesIncomplete {
		return false
	}
	n := len(write.BeforeBytes) + len(write.AfterBytes)
	if len(o.Facts.SourceNav.Writes) >= api.MaxFileEdits || n > api.MaxFileEditBytes-o.sourceWriteBytes {
		o.DiscardSourceWrites()
		return false
	}
	o.sourceWriteBytes += n
	return true
}

// Keep commit order, including repeated transitions (A→B→A→B). A child's
// private reads and execution ID do not belong to the program's delivery.
func (o *ToolInvocationOut) mergeSourceWrites(child *ToolInvocationOut) {
	if child.sourceWritesIncomplete {
		o.DiscardSourceWrites()
		return
	}
	for _, write := range child.Facts.SourceNav.Writes {
		if !o.reserveSourceWrite(write) {
			return
		}
		o.Facts.SourceNav.Writes = append(o.Facts.SourceNav.Writes, write)
	}
}
