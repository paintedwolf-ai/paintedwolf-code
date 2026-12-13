package policyfacts

import (
	"context"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolreach"
)

const (
	maxPythonOutsidePathsDisplayBytes = 128
	maxPythonFoldersDisplayBytes      = 80

	pythonDisplaySep           = ", "
	pythonDisplayOmission      = "…"
	pythonDisplayListOmission  = ", …"
	pythonFoldersFallbackLabel = "its mounted folders"
)

// projectPythonOutsidePaths converts a tool invocation's aggregated outside-path
// observations into the four bounded OAR facts for PYTHON_PATH_OUTSIDE_FOLDERS.
func projectPythonOutsidePaths(ctx context.Context, obs *guidance.PythonOutsidePaths) (attempts int64, pathsDisplay, foldersDisplay, readRoute string) {
	if obs.Empty() {
		return 0, "", "", ""
	}
	attempts = int64(obs.Summary.Attempts)
	pathsDisplay = formatPythonOutsidePathsDisplay(obs.Summary.Samples)
	foldersDisplay = formatPythonFoldersDisplay(obs.FolderVars)
	readRoute = pythonOutsideReadRoute(ctx)
	return attempts, pathsDisplay, foldersDisplay, readRoute
}

func pythonOutsideReadRoute(ctx context.Context) string {
	reach := toolreach.FromContext(ctx)
	if reach.Status(toolreach.ProgramTool) == toolreach.Callable && reach.Program("cat") {
		return "command"
	}
	if reach.Status("read") == toolreach.Callable {
		return "read"
	}
	return "attach"
}

func formatPythonOutsidePathsDisplay(samples []pythonruntime.OutsidePathSample) string {
	if len(samples) == 0 {
		return strconv.Quote("/")
	}
	quoted := make([]string, len(samples))
	for i, s := range samples {
		quoted[i] = strconv.Quote(s.Path)
	}
	if joined := strings.Join(quoted, pythonDisplaySep); len(joined) <= maxPythonOutsidePathsDisplayBytes {
		return joined
	}
	if len(samples) == 1 {
		return quoteClampedLabel(samples[0].Path, maxPythonOutsidePathsDisplayBytes)
	}

	firstBudget := maxPythonOutsidePathsDisplayBytes - len(pythonDisplayListOmission)
	first := quoteClampedLabel(samples[0].Path, firstBudget)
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
		if remaining > 0 {
			reserve = len(pythonDisplayListOmission)
		}
		if used+need+reserve <= maxPythonOutsidePathsDisplayBytes {
			parts = append(parts, quoted[i])
			used += need
			continue
		}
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
		return pythonFoldersFallbackLabel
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
	if len(s) <= budget {
		return s
	}
	contentBudget := max(budget-len(pythonDisplayOmission), 0)
	n := contentBudget
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + pythonDisplayOmission
}
