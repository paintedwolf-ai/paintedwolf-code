package hitl

import (
	"slices"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// OperationWritesFor is the file-write effect of the operation bound for a
// call, and nil when none is bound or its owner refused before an effect was
// selected.
func OperationWritesFor(bound *toolcontract.BoundOperation) *bool {
	if bound == nil || bound.Effects() == 0 {
		return nil
	}
	writes := bound.WritesFiles()
	return &writes
}

// Writes reports whether the call changes files: it declares a write target, or
// the operation or contract behind it declares the effect without naming a path.
func (in ActionInvocation) Writes() bool {
	if in.DeclaresWriteTarget() {
		return true
	}
	if in.OperationWrites != nil {
		return *in.OperationWrites
	}
	if toolcontract.MutatesContent(in.Tool) {
		return true
	}
	contract, ok := toolcontract.Lookup(in.Tool)
	return ok && contract.WritesFiles(in.Args)
}

// DeclaresWriteTarget reports whether the call names a path it writes.
func (in ActionInvocation) DeclaresWriteTarget() bool {
	return slices.ContainsFunc(in.NativePathTargets, func(target NativePathTarget) bool { return target.Write })
}
