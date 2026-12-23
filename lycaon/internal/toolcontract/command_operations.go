package toolcontract

import (
	"slices"
	"strings"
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
	return IsClass(name, ClassProgramExecution) || CommandFormTool(name)
}

// HistoricalCommandFormTool reports whether name is a retired tool whose
// authoritative retirement record in schemas/agent-public-retirements.json
// preserves a prior tool-and-command-form disposition (distinct from shipped
// v1.0.2 releases, and distinct from routine RetiredToCommand tools that never
// ran as command-form programs).
func HistoricalCommandFormTool(name string) bool {
	r, ok := Retired(name)
	return ok && r.PriorDisposition == DispositionToolAndCommandForm &&
		RetiredToCommand(name) && !CommandFormTool(name) && !IsCommandOperation(name)
}

// HistoricalPartialFileChange reports whether a recorded write came from a
// retired tool that changed part of a file, so its receipt never stands for the
// whole file.
func HistoricalPartialFileChange(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "edit", "replace_lines", "jq_edit", "code_rewrite":
		return true
	default:
		return false
	}
}

// RecordedFileChange reports whether a recorded call changed project files. It
// covers the live tools and the retired tools that edited part of a file, so a
// stored session reads the same after those tools leave the catalog.
func RecordedFileChange(name string) bool {
	return ChangesFiles(name) || HistoricalPartialFileChange(name)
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
