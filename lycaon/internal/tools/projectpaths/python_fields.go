package projectpaths

import (
	"path"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func resolvePythonField(tc tools.ToolContext, layout PythonLayout, baseCWD *PythonBoundTarget, raw string, forScript bool) (PythonMountEntry, string, string, error) {
	// Leading "./" selects an ordinary literal filename relative to cwd even
	// when its next component begins with "@" or "$".
	if strings.HasPrefix(raw, "./") {
		return resolveRelativePythonField(layout, baseCWD, strings.TrimPrefix(raw, "./"))
	}
	if strings.HasPrefix(raw, "$") {
		return resolveVariablePythonField(tc, layout, raw, forScript)
	}
	if strings.HasPrefix(raw, "@") {
		return resolveLabelPythonField(layout, raw, forScript)
	}
	if strings.HasPrefix(raw, "/") {
		cleaned := normalizeGuestPosix(raw)
		if pythonruntime.IsReservedGuestPath(cleaned) || layout.IsBlockedPath(cleaned) {
			return PythonMountEntry{}, "", "unavailable", nil
		}
		entry, rel, ok := layout.MatchAbsolute(cleaned)
		if !ok {
			return PythonMountEntry{}, "", "outside", nil
		}
		return entry, rel, "", nil
	}
	return resolveRelativePythonField(layout, baseCWD, raw)
}

func resolveVariablePythonField(tc tools.ToolContext, layout PythonLayout, raw string, forScript bool) (PythonMountEntry, string, string, error) {
	varName, sub, ok := projectroot.ParseVariablePrefix(raw)
	if !ok {
		if forScript {
			return PythonMountEntry{}, "", "", toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": "invalid folder variable: " + raw, "tool": "python"})
		}
		return PythonMountEntry{}, "", "outside", nil
	}
	// Variables are case-sensitive.
	for _, e := range layout.Usable {
		if e.Variable == varName {
			return bindRootedSubpath(layout, e, sub)
		}
	}
	for _, e := range layout.Entries {
		if e.Variable == varName && !e.Usable {
			return PythonMountEntry{}, "", "unavailable", nil
		}
	}
	if _, matched, err := projectroot.ExpandVariableAddress(tc.Source.Roots, raw); matched && err != nil {
		if forScript {
			return PythonMountEntry{}, "", "", toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": err.Error(), "tool": "python"})
		}
		return PythonMountEntry{}, "", "outside", nil
	}
	if forScript {
		return PythonMountEntry{}, "", "", toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": "unknown folder variable: $" + varName, "tool": "python"})
	}
	return PythonMountEntry{}, "", "outside", nil
}

func resolveLabelPythonField(layout PythonLayout, raw string, forScript bool) (PythonMountEntry, string, string, error) {
	rest := strings.TrimPrefix(raw, "@")
	label, sub, _ := strings.Cut(rest, "/")
	for _, e := range layout.Usable {
		if strings.EqualFold(e.Label, label) {
			return bindRootedSubpath(layout, e, sub)
		}
	}
	for _, e := range layout.Entries {
		if strings.EqualFold(e.Label, label) && !e.Usable {
			return PythonMountEntry{}, "", "unavailable", nil
		}
	}
	if forScript {
		return PythonMountEntry{}, "", "", toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{"reason": "unknown root label: " + label, "tool": "python"})
	}
	return PythonMountEntry{}, "", "outside", nil
}

func bindRootedSubpath(layout PythonLayout, entry PythonMountEntry, sub string) (PythonMountEntry, string, string, error) {
	rel, ok := cleanConfinedSubpath(sub)
	if !ok {
		return PythonMountEntry{}, "", "outside", nil
	}
	guestPath := joinGuestPosix(entry.LogicalDir, rel)
	if pythonruntime.IsReservedGuestPath(guestPath) || layout.IsBlockedPath(guestPath) {
		return PythonMountEntry{}, "", "unavailable", nil
	}
	// Prefer a more specific nested mount so nested authority is preserved.
	if nested, nestedRel, matched := layout.MatchAbsolute(guestPath); matched {
		return nested, nestedRel, "", nil
	}
	return entry, rel, "", nil
}

func resolveRelativePythonField(layout PythonLayout, baseCWD *PythonBoundTarget, relRaw string) (PythonMountEntry, string, string, error) {
	var baseGuest string
	if baseCWD != nil && baseCWD.GuestPath != "" {
		baseGuest = baseCWD.GuestPath
	} else if layout.DefaultEntry != nil {
		baseGuest = layout.DefaultEntry.LogicalDir
	} else {
		return PythonMountEntry{}, "", "outside", nil
	}
	joined := normalizeGuestPosix(path.Join(baseGuest, relRaw))
	if pythonruntime.IsReservedGuestPath(joined) || layout.IsBlockedPath(joined) {
		return PythonMountEntry{}, "", "unavailable", nil
	}
	entry, rel, ok := layout.MatchAbsolute(joined)
	if !ok {
		return PythonMountEntry{}, "", "outside", nil
	}
	return entry, rel, "", nil
}

func cleanConfinedSubpath(sub string) (string, bool) {
	if sub == "" || sub == "." {
		return "", true
	}
	cleaned := path.Clean(sub)
	if cleaned == "." {
		return "", true
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	return cleaned, true
}
