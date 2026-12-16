package tools

import (
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// AllowedInAsk checks the compiled native contract or the connected tool's declaration.
func AllowedInAsk(meta ToolMeta) bool {
	if meta.IsMCP() {
		return meta.ReadOnlyHint
	}
	contract, ok := toolcontract.Lookup(meta.Name)
	return ok && contract.AskAllowed
}

func AskModeReject(tool string) *toolrejection.ToolReject {
	return &toolrejection.ToolReject{Code: policycode.SessionAskModeActive, Data: map[string]any{"tool": tool}}
}

// AskModeCommandFieldReject refuses command envelope parameters that are pruned
// from the read-only Ask schema. It checks key presence only and omits caller
// values from the rejection payload.
func AskModeCommandFieldReject(tool string, args map[string]any) *toolrejection.ToolReject {
	if !toolcontract.IsClass(tool, toolcontract.ClassAskReadOnlySurface) || len(args) == 0 {
		return nil
	}
	for _, field := range toolschema.CommandReadOnlyPrunedFields() {
		if _, present := args[field]; present {
			return &toolrejection.ToolReject{
				Code: policycode.SessionAskModeActive,
				Data: map[string]any{"tool": tool, "field": field},
			}
		}
	}
	return nil
}
