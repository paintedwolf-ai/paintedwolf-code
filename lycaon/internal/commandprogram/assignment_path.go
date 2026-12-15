package commandprogram

import "context"

// Retain at most one missing folder name per scalar. Its value remains
// ordinary shell data until an owner consumes it in a path position.
type scalarAssignment struct {
	value, missingFolder string
}

func (a assignment) scalar() scalarAssignment {
	return scalarAssignment{value: a.value, missingFolder: a.missingFolder}
}

func (f *frame) missingFolder(field Field) string {
	for _, missing := range field.UnsetExpansions() {
		if f.e.expander.files != nil && f.e.expander.files.ReservedFolder(missing.Name) {
			return missing.Name
		}
	}
	return ""
}

func (a scalarAssignment) apply(ctx context.Context, vars *Variables, name string, appendMode bool) error {
	return vars.assignScalar(ctx, name, a, appendMode)
}

func (f *frame) MissingFolder(name string, index int64) string {
	if entry, ok := f.prefix[name]; ok {
		if index == 0 {
			return entry.missingFolder
		}
		return ""
	}
	return f.state.vars.MissingFolder(name, index)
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

func (f *frame) ElementFolders(name string) []string {
	if entry, ok := f.prefix[name]; ok {
		return []string{entry.missingFolder}
	}
	return f.state.vars.ElementFolders(name)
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
