package policyfacts

import (
	"context"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/toolreach"
)

const (
	maxPythonOutsidePathsDisplayBytes = 128
	maxPythonFoldersDisplayBytes      = 80

	pythonDisplaySep          = ", "
	pythonDisplayOmission     = "…"
	pythonDisplayListOmission = ", …"

	// outsideReadProgram is the native program the command route offers for
	// an outside read; the PYTHON_PATH_OUTSIDE_FOLDERS copy names it.
	outsideReadProgram = "cat"
)

// ObservePythonOutsidePaths projects a tool invocation's aggregated
// outside-path observations onto gc for PYTHON_PATH_OUTSIDE_FOLDERS and
// PYTHON_LOOK_OUTSIDE_FOLDERS.
func ObservePythonOutsidePaths(ctx context.Context, gc *oar.GuardContext, obs *guidance.PythonOutsidePaths) {
	if gc == nil || obs.Empty() {
		return
	}
	p := projectPythonOutsidePaths(ctx, obs)
	gc.Invocation.PythonOutsideAttempts = int64(p.attempts)
	gc.Invocation.PythonOutsideLooks = p.looks
	gc.Invocation.PythonOutsideReadRoute = p.readRoute
	gc.PutRejectData(policycode.PythonPathOutsideFolders.String(), map[string]any{
		"python_outside_attempts":   p.attempts,
		"python_outside_read_route": string(p.readRoute),
	})
	gc.PutRejectData(policycode.PythonLookOutsideFolders.String(), map[string]any{
		"python_outside_looks": p.looks,
	})
	gc.ObservationData["python_outside_paths_display"] = p.pathsDisplay
	gc.ObservationData["python_outside_withheld"] = p.withheld
	gc.ObservationData["python_outside_looks_display"] = p.looksDisplay
	gc.ObservationData["python_folders_display"] = p.foldersDisplay
}

// pythonOutsideFacts are the bounded OAR facts of both advisories.
// Empty displays mean no path or folder variable was recorded; the pack
// copy states that case.
type pythonOutsideFacts struct {
	attempts       int64
	pathsDisplay   string
	withheld       bool
	looks          int64
	looksDisplay   string
	foldersDisplay string
	readRoute      oar.PythonOutsideReadRoute
}

// projectPythonOutsidePaths converts a tool invocation's aggregated
// outside-path observations into the OAR facts of both advisories.
func projectPythonOutsidePaths(ctx context.Context, obs *guidance.PythonOutsidePaths) pythonOutsideFacts {
	if obs.Empty() {
		return pythonOutsideFacts{}
	}
	paths, withheld := formatPythonOutsidePathsDisplay(obs.Summary.Samples, obs.Summary.HasOmitted)
	looks, _ := formatPythonOutsidePathsDisplay(obs.Summary.Looked, obs.Summary.LookedOmitted)
	return pythonOutsideFacts{
		attempts:       int64(obs.Summary.Attempts),
		pathsDisplay:   paths,
		withheld:       withheld,
		looks:          int64(len(obs.Summary.Looked)),
		looksDisplay:   looks,
		foldersDisplay: formatPythonFoldersDisplay(obs.FolderVars),
		readRoute:      pythonOutsideReadRoute(ctx),
	}
}

func pythonOutsideReadRoute(ctx context.Context) oar.PythonOutsideReadRoute {
	reach := toolreach.FromContext(ctx)
	if reach.Status(toolreach.ProgramTool) == toolreach.Callable && reach.Program(outsideReadProgram) {
		return oar.PythonOutsideReadRouteCommand
	}
	if reach.Status(toolreach.ReadTool) == toolreach.Callable {
		return oar.PythonOutsideReadRouteRead
	}
	return oar.PythonOutsideReadRouteAttach
}

// formatPythonOutsidePathsDisplay quotes the recorded paths within the
// display bound and reports whether any was withheld for length.
// It returns "" when no path can be shown.
func formatPythonOutsidePathsDisplay(recorded []pythonruntime.OutsidePathSample, omitted bool) (string, bool) {
	var samples []pythonruntime.OutsidePathSample
	withheld := false
	for _, s := range recorded {
		if s.Withheld {
			withheld = true
			continue
		}
		samples = append(samples, s)
	}
	if len(samples) == 0 {
		return "", withheld
	}
	return formatQuotedPaths(samples, omitted), withheld
}

func formatQuotedPaths(samples []pythonruntime.OutsidePathSample, hasOmitted bool) string {
	rawLabel := func(s pythonruntime.OutsidePathSample) string { return s.Path }
	quoted := make([]string, len(samples))
	for i, s := range samples {
		quoted[i] = strconv.Quote(rawLabel(s))
	}
	if !hasOmitted {
		if joined := strings.Join(quoted, pythonDisplaySep); len(joined) <= maxPythonOutsidePathsDisplayBytes {
			return joined
		}
	} else {
		if joined := strings.Join(quoted, pythonDisplaySep) + pythonDisplayListOmission; len(joined) <= maxPythonOutsidePathsDisplayBytes {
			return joined
		}
	}
	if len(samples) == 1 && !hasOmitted {
		return quoteClampedLabel(rawLabel(samples[0]), maxPythonOutsidePathsDisplayBytes)
	}

	firstBudget := maxPythonOutsidePathsDisplayBytes - len(pythonDisplayListOmission)
	first := quoteClampedLabel(rawLabel(samples[0]), firstBudget)
	if first != quoted[0] {
		return first + pythonDisplayListOmission
	}

	parts := make([]string, 0, len(samples))
	parts = append(parts, first)
	used := len(first)
	for i := 1; i < len(samples); i++ {
		remaining := len(samples) - 1 - i
		need := len(pythonDisplaySep) + len(quoted[i])
		reserve := 0
		if remaining > 0 || hasOmitted {
			reserve = len(pythonDisplayListOmission)
		}
		if used+need+reserve <= maxPythonOutsidePathsDisplayBytes {
			parts = append(parts, quoted[i])
			used += need
			continue
		}
		return strings.Join(parts, pythonDisplaySep) + pythonDisplayListOmission
	}
	if hasOmitted {
		return strings.Join(parts, pythonDisplaySep) + pythonDisplayListOmission
	}
	return strings.Join(parts, pythonDisplaySep)
}

// quoteClampedLabel formats raw as a double-quoted, control-escaped Go string
// within budget UTF-8 bytes, preserving valid UTF-8 and escape boundaries and
// reserving room for the omission marker and closing quote when truncated.
func quoteClampedLabel(raw string, budget int) string {
	quoted := strconv.Quote(raw)
	if len(quoted) <= budget {
		return quoted
	}
	// Reserve opening quote (1), omission marker (3), and closing quote (1).
	const overhead = 1 + len(pythonDisplayOmission) + 1
	contentBudget := max(budget-overhead, 0)
	var b strings.Builder
	b.Grow(budget)
	b.WriteByte('"')
	used := 0
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRuneInString(raw[i:])
		var esc string
		if r == utf8.RuneError && size == 1 {
			esc = strconv.Quote(raw[i : i+1])
		} else {
			esc = strconv.Quote(string(r))
		}
		// Strip the surrounding quotes added by strconv.Quote.
		inner := esc[1 : len(esc)-1]
		if used+len(inner) > contentBudget {
			break
		}
		b.WriteString(inner)
		used += len(inner)
		i += size
	}
	b.WriteString(pythonDisplayOmission)
	b.WriteByte('"')
	return b.String()
}

func formatPythonFoldersDisplay(folderVars []string) string {
	formatted := make([]string, 0, len(folderVars))
	seen := make(map[string]struct{}, len(folderVars))
	for _, v := range folderVars {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		formatted = append(formatted, "$"+v)
	}
	if len(formatted) == 0 {
		return ""
	}
	if joined := strings.Join(formatted, pythonDisplaySep); len(joined) <= maxPythonFoldersDisplayBytes {
		return joined
	}
	if len(formatted) == 1 {
		return clampUTF8WithOmission(formatted[0], maxPythonFoldersDisplayBytes)
	}

	firstBudget := maxPythonFoldersDisplayBytes - len(pythonDisplayListOmission)
	if len(formatted[0]) > firstBudget {
		return clampUTF8WithOmission(formatted[0], firstBudget) + pythonDisplayListOmission
	}

	parts := make([]string, 0, len(formatted))
	parts = append(parts, formatted[0])
	used := len(formatted[0])
	for i := 1; i < len(formatted); i++ {
		remaining := len(formatted) - 1 - i
		need := len(pythonDisplaySep) + len(formatted[i])
		reserve := 0
		if remaining > 0 {
			reserve = len(pythonDisplayListOmission)
		}
		if used+need+reserve <= maxPythonFoldersDisplayBytes {
			parts = append(parts, formatted[i])
			used += need
			continue
		}
		return strings.Join(parts, pythonDisplaySep) + pythonDisplayListOmission
	}
	return strings.Join(parts, pythonDisplaySep)
}

func clampUTF8WithOmission(s string, budget int) string {
	return runeclamp.FitBytesWithMarker(s, budget, pythonDisplayOmission)
}
