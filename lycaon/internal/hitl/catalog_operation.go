package hitl

import (
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// CatalogOperation is a program stage running as its catalog command's own
// execution. Its facts come from the catalog form, never from a registry tool
// that shares the command's name.
type CatalogOperation struct {
	// LaunchesProcess is the catalog form's declared external execution.
	LaunchesProcess bool
}

// CatalogOperationFor describes a bound stage that is its catalog command's
// own execution, and nil for every other operation.
func CatalogOperationFor(bound *toolcontract.BoundOperation) *CatalogOperation {
	if bound == nil {
		return nil
	}
	return CatalogOperationOf(bound.Definition())
}

// CatalogOperationOf describes a definition that is its catalog command's own
// execution, and nil for every other definition.
func CatalogOperationOf(definition toolcontract.OperationDefinition) *CatalogOperation {
	spec, ok := toolcontract.CatalogCommandOf(definition)
	if !ok {
		return nil
	}
	return &CatalogOperation{LaunchesProcess: spec.LaunchesProcess()}
}

// RegistryTool names the registry tool whose declared facts apply to the
// invocation: Tool, or none for a catalog operation.
func (in ActionInvocation) RegistryTool() string {
	if in.CatalogOperation != nil {
		return ""
	}
	return strings.TrimSpace(in.Tool)
}
