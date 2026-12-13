package toolcontract

import "slices"

// ToolPropertySourceSymbol is the compiled producer symbol bound to catalog-derived
// OAR tool-property facts.
const ToolPropertySourceSymbol = "github.com/lycaon/lycaon/internal/toolcontract.InvocationClassesOf"

// ToolPropertyBinding describes one catalog-derived boolean tool property exposed
// to OAR fact assembly without importing internal/oar.
type ToolPropertyBinding struct {
	// Property is the tool_property key declared in oar-profile.yaml.
	Property string
	// FactName is the fully-qualified OAR host fact name.
	FactName string
	// SourceSymbol is the compiled producer symbol in this package.
	SourceSymbol string
	// Description summarizes the catalog source of this property.
	Description string
	// Read extracts this property's boolean value from InvocationClasses.
	Read func(InvocationClasses) bool
}

var toolPropertyBindings = []ToolPropertyBinding{
	{
		Property:     "state",
		FactName:     "paintedwolf.tool_is_state",
		SourceSymbol: ToolPropertySourceSymbol,
		Description:  "catalog tool contract owner is workflow_state",
		Read:         func(c InvocationClasses) bool { return c.State },
	},
	{
		Property:     "delegation",
		FactName:     "paintedwolf.tool_is_delegation",
		SourceSymbol: ToolPropertySourceSymbol,
		Description:  "catalog tool class delegation",
		Read:         func(c InvocationClasses) bool { return c.Delegation },
	},
	{
		Property:     "python",
		FactName:     "paintedwolf.tool_is_python",
		SourceSymbol: ToolPropertySourceSymbol,
		Description:  "catalog tool class python_execution",
		Read:         func(c InvocationClasses) bool { return c.Python },
	},
	{
		Property:     "program",
		FactName:     "paintedwolf.tool_is_program",
		SourceSymbol: ToolPropertySourceSymbol,
		Description:  "catalog tool class program_execution",
		Read:         func(c InvocationClasses) bool { return c.Program },
	},
	{
		Property:     "task",
		FactName:     "paintedwolf.tool_is_task",
		SourceSymbol: ToolPropertySourceSymbol,
		Description:  "catalog tool class task_dispatch",
		Read:         func(c InvocationClasses) bool { return c.Task },
	},
	{
		Property:     "payload_chunkable",
		FactName:     "paintedwolf.tool_payload_chunkable",
		SourceSymbol: ToolPropertySourceSymbol,
		Description:  "catalog tool contract chunkable_payload property",
		Read:         func(c InvocationClasses) bool { return c.PayloadChunkable },
	},
	{
		Property:     "handoff",
		FactName:     "paintedwolf.tool_is_handoff",
		SourceSymbol: ToolPropertySourceSymbol,
		Description:  "catalog tool contract owner is handoff",
		Read:         func(c InvocationClasses) bool { return c.Handoff },
	},
}

// ToolPropertyBindings returns the catalog-derived tool-property OAR binding
// descriptors in declaration order. OAR host assembly consumes this list directly
// so each tool property has one binding definition.
func ToolPropertyBindings() []ToolPropertyBinding {
	return slices.Clone(toolPropertyBindings)
}

// ToolPropertyBindingByKey looks up a tool-property binding by its oar-profile.yaml
// tool_property key.
func ToolPropertyBindingByKey(property string) (ToolPropertyBinding, bool) {
	for _, b := range toolPropertyBindings {
		if b.Property == property {
			return b, true
		}
	}
	return ToolPropertyBinding{}, false
}
