package oartest

import "github.com/lycaon/lycaon/internal/oar"

// ToolCallContext is a guard context that has observed one tool call, as
// session fact filling does before guard observers run.
func ToolCallContext(tool string, args map[string]any) *oar.GuardContext {
	gc := oar.NewGuardContext()
	gc.ObserveToolCall(tool, args)
	gc.DeriveToolClassFacts()
	return gc
}
