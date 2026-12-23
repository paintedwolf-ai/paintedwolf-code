package scratch

import (
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
)

// SaveAsConflict reports sibling calls that must not run together: both save to
// the same scratch file, one saves a file the other names, or a save_as or
// scratch path argument is invalid.
func SaveAsConflict(aName string, aArgs map[string]any, bName string, bArgs map[string]any) bool {
	aEff, aHas, aOK := normalizedSaveAsDest(aName, aArgs)
	bEff, bHas, bOK := normalizedSaveAsDest(bName, bArgs)
	if !aHas && !bHas {
		return false
	}
	if (aHas && !aOK) || (bHas && !bOK) {
		return true
	}
	if aHas && bHas && aEff.BatchConflictKey == bEff.BatchConflictKey {
		return true
	}
	if aHas && argsReferenceScratchDest(bArgs, aEff.NormalizedPath) {
		return true
	}
	if bHas && argsReferenceScratchDest(aArgs, bEff.NormalizedPath) {
		return true
	}
	return false
}

func normalizedSaveAsDest(toolName string, args map[string]any) (DestinationEffect, bool, bool) {
	if args == nil {
		return DestinationEffect{}, false, true
	}
	raw, exists := args[SaveAsArgName]
	if !exists || raw == nil {
		return DestinationEffect{}, false, true
	}
	s, ok := raw.(string)
	if !ok {
		return DestinationEffect{}, true, false
	}
	effect, err := BuildDestinationEffect(toolName, s)
	if err != nil {
		return DestinationEffect{}, true, false
	}
	return effect, true, true
}

func argsReferenceScratchDest(args map[string]any, canonicalDest string) bool {
	if args == nil {
		return false
	}
	for _, key := range []string{"path", "dest", "stdin_from", "stdout_to", "stderr_to"} {
		if s, ok := args[key].(string); ok {
			area, _, addressed := projectroot.SessionAddress(strings.TrimSpace(strings.ReplaceAll(s, "\\", "/")))
			if addressed && area == projectroot.VirtualScratchLabel {
				dest, err := NormalizeDestination(s)
				if err != nil || dest.DisplayPath == canonicalDest {
					return true
				}
			}
		}
	}
	return false
}
