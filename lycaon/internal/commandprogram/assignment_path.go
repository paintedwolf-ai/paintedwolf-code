package commandprogram

import "context"

// Retain at most one missing folder name per scalar. Its value remains
// ordinary shell data until an owner consumes it in a path position.
type scalarAssignment struct {
	value, missingFolder, text string
}

func (a assignment) scalar() scalarAssignment {
	return scalarAssignment{value: a.value, missingFolder: a.missingFolder, text: a.text}
}

func (a scalarAssignment) apply(ctx context.Context, vars *Variables, name string, appendMode bool) error {
	return vars.assignScalar(ctx, name, a, appendMode)
}

func (v *Variables) MissingFolder(name string, index int64) string {
	entry := v.values[name]
	if entry.array {
		return entry.elements[index].missingFolder
	}
	if index == 0 {
		return entry.missingFolder
	}
	return ""
}

func (v *Variables) ElementFolders(name string) []string {
	entry := v.values[name]
	if entry.array {
		return entry.orderedFolders
	}
	if entry.missingFolder != "" {
		return []string{entry.missingFolder}
	}
	return nil
}

// missingFolder is the reserved folder an unset expansion in field lost, so
// an assignment keeps naming it; empty when the field lost none.
func (e *WordExpander) missingFolder(field Field) string {
	for _, missing := range field.UnsetExpansions() {
		if e.files != nil && e.files.ReservedFolder(missing.Name) {
			return missing.Name
		}
	}
	return ""
}
