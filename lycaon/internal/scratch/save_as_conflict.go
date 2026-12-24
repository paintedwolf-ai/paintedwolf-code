package scratch

// SaveAsConflict reports sibling calls that must not run together: both save to
// the same scratch file, or a save_as argument is invalid.
func SaveAsConflict(aArgs, bArgs map[string]any) bool {
	aDest, aHas, aOK := saveAsDestination(aArgs)
	bDest, bHas, bOK := saveAsDestination(bArgs)
	if !aOK || !bOK {
		return true
	}
	return aHas && bHas && aDest == bDest
}

func saveAsDestination(args map[string]any) (dest Destination, has, ok bool) {
	raw, exists := args[SaveAsArgName]
	if !exists || raw == nil {
		return Destination{}, false, true
	}
	s, ok := raw.(string)
	if !ok {
		return Destination{}, true, false
	}
	dest, err := NormalizeDestination(s)
	return dest, true, err == nil
}
