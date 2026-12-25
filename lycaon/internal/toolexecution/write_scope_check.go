package toolexecution

import (
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/writescope"
)

// writeScopeCheck judges every place a prepared change reaches, so an operation
// falls under the write scope without asking for it. Owners check the named
// path earlier only to refuse before they prepare anything.
func (e *Boundary) writeScopeCheck(tool string) tools.WriteScopeCheck {
	source, ok := e.Metadata.policy.(interface{ WriteBoundary() *sandbox.Boundary })
	if !ok {
		return nil
	}
	boundary := source.WriteBoundary()
	if boundary == nil {
		return nil
	}
	return writescope.Check(boundary, tool)
}
