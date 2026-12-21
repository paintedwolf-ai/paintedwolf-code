package toolcontract

import (
	"slices"
	"sync"
)

// RoutineSchemaRetired is the catalog disposition of a tool whose routine
// work runs through command. Its contract stays the operation that command
// programs bind; it is never offered to a model as a tool.
const RoutineSchemaRetired = "replace-routine-schema"

var commandOperations = sync.OnceValues(func() (map[string]bool, error) {
	catalog, err := operationLanguage()
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, disposition := range catalog.Tools {
		if disposition.Disposition == RoutineSchemaRetired {
			out[disposition.Tool] = true
		}
	}
	return out, nil
})

// IsCommandOperation reports whether name is served only through command
// programs. The compiled catalog is validated at generation, so a decode
// failure classifies nothing.
func IsCommandOperation(name string) bool {
	operations, err := commandOperations()
	return err == nil && operations[name]
}

// CommandOperations lists the command-only operation identities in name order.
func CommandOperations() ([]string, error) {
	operations, err := commandOperations()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(operations))
	for name := range operations {
		out = append(out, name)
	}
	slices.Sort(out)
	return out, nil
}

// CommandFormTool reports whether a callable tool runs through its command form.
func CommandFormTool(name string) bool {
	tools, err := commandFormTools()
	return err == nil && tools[name]
}

var commandFormTools = sync.OnceValues(func() (map[string]bool, error) {
	catalog, err := ReadOnlyLanguageV1()
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, disposition := range catalog.Tools {
		if disposition.Disposition == DispositionToolAndCommandForm {
			out[disposition.Tool] = true
		}
	}
	return out, nil
})

// ProgramResultTool reports whether a tool's result is a command program outcome.
func ProgramResultTool(name string) bool {
	return name == "command" || name == "verify" || CommandFormTool(name)
}

// historicalCommandFormTools records formerly released tool-and-command-form
// tools that produced CommandProgram receipts before retirement. Routine tools
// that merely have "command" as a retirement successor (for example read, find,
// edit, replace_lines, jq_edit) never ran as command-form programs and are
// intentionally excluded.
var historicalCommandFormTools = map[string]bool{
	"code_rewrite": true,
	"summarize":    true,
	"survey_repo":  true,
}

// HistoricalCommandFormTool reports whether name is a retired tool whose
// released disposition was tool-and-command-form (so persisted sessions may
// still hold bound CommandProgram receipts for it).
func HistoricalCommandFormTool(name string) bool {
	return historicalCommandFormTools[name] && RetiredToCommand(name) && !IsCommandOperation(name)
}

// HistoricalCommandFormTools returns the sorted list of retired
// tool-and-command-form tools whose persisted sessions may carry bound
// CommandProgram receipts. Verified against dispositions.json history in
// test/contract/invariants/specsync.
func HistoricalCommandFormTools() []string {
	out := make([]string, 0, len(historicalCommandFormTools))
	for name := range historicalCommandFormTools {
		if HistoricalCommandFormTool(name) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// ProgramResultProvenanceTool reports whether persisted or live tool results
// for name may carry bound CommandProgram provenance.
func ProgramResultProvenanceTool(name string) bool {
	return ProgramResultTool(name) || HistoricalCommandFormTool(name)
}

// RetiredCommandForms returns the native forms that replaced a retired tool, and
// whether name is one. A retired tool may have no direct form.
func RetiredCommandForms(name string) ([]string, bool) {
	if !IsCommandOperation(name) {
		return nil, false
	}
	catalog, err := ReadOnlyLanguageV1()
	if err != nil {
		return nil, true
	}
	for _, disposition := range catalog.Tools {
		if disposition.Tool == name {
			return slices.Clone(disposition.CommandForms), true
		}
	}
	return nil, true
}
