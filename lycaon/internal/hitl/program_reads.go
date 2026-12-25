package hitl

import (
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// ProgramReads names the places a yes to this decision opens for the rest of
// the program: those of a card that asks only about ordinary reading outside
// the project. A card with any other reason answers its own action alone.
func ProgramReads(action ProposedAction, decision *gate.Decision) []pathgrant.Path {
	if decision == nil || decision.File == nil {
		return nil
	}
	if action.Invocation.EntryTool == "" && !toolcontract.IsClass(action.Invocation.Tool, toolcontract.ClassProgramExecution) {
		return nil
	}
	for _, reason := range decision.Gates() {
		if reason != api.GateOutsideRootsRead {
			return nil
		}
	}
	for _, target := range append([]gate.FileTarget{*decision.File}, decision.File.Others...) {
		if target.Mode != gate.ModeRead || target.Sensitive || target.ProtectedSubject {
			return nil
		}
	}
	subjects, err := SelectedFileSubjects(action, *decision.File)
	if err != nil {
		return nil
	}
	reads := make([]pathgrant.Path, 0, len(subjects))
	for _, subject := range subjects {
		reads = append(reads, pathgrant.Path{Path: subject.Path, Access: pathgrant.AccessRead, Tree: subject.Folder})
	}
	return reads
}
