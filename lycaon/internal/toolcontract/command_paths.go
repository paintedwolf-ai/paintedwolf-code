package toolcontract

// CommandPaths groups bound file operands by access direction. A nil group
// is absent on the wire; an empty group records that direction explicitly.
type CommandPaths struct {
	Reads, Writes []string
	// Folders are the operands above that the operation makes or fills as folders.
	Folders []string
}

// Put records only the directions the producer supplied.
func (p CommandPaths) Put(args map[string]any) {
	groups := map[string]any{}
	if p.Reads != nil {
		groups["read"] = pathValues(p.Reads)
	}
	if p.Writes != nil {
		groups["write"] = pathValues(p.Writes)
	}
	if len(p.Folders) > 0 {
		groups["folders"] = pathValues(p.Folders)
	}
	args["path_targets"] = groups
}

func pathValues(paths []string) []any {
	out := make([]any, len(paths))
	for i, path := range paths {
		out[i] = path
	}
	return out
}

func commandPathLists(args map[string]any) (reads, writes, folders []any, present bool) {
	raw, present := args["path_targets"]
	groups, _ := raw.(map[string]any)
	reads, _ = groups["read"].([]any)
	writes, _ = groups["write"].([]any)
	folders, _ = groups["folders"].([]any)
	return reads, writes, folders, present
}

// CommandPathsFrom reads string operands without interpreting any other
// argument or converting malformed values to filenames. The bool reports
// whether the projection was supplied, including an empty or malformed one.
func CommandPathsFrom(args map[string]any) (CommandPaths, bool) {
	reads, writes, folders, present := commandPathLists(args)
	return CommandPaths{Reads: pathStrings(reads), Writes: pathStrings(writes), Folders: pathStrings(folders)}, present
}

func pathStrings(values []any) []string {
	if values == nil {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, item := range values {
		if path, ok := item.(string); ok {
			out = append(out, path)
		}
	}
	return out
}

// SingleCommandWrite requires exactly one original item: filtering a
// malformed sibling must never turn an ambiguous destination into one.
func SingleCommandWrite(args map[string]any) string {
	_, writes, _, _ := commandPathLists(args)
	if len(writes) != 1 {
		return ""
	}
	path, _ := writes[0].(string)
	return path
}

// MapCommandPaths updates only string operands in a presentation copy.
func MapCommandPaths(args map[string]any, display func(string) string) {
	reads, writes, folders, _ := commandPathLists(args)
	for _, group := range [][]any{reads, writes, folders} {
		for i, item := range group {
			if path, ok := item.(string); ok {
				group[i] = display(path)
			}
		}
	}
}
