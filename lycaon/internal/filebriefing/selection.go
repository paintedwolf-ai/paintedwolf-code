package filebriefing

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/textrank"
	"github.com/lycaon/lycaon/internal/tokenest"
)

// sourceWindow is one quoted range that starts at a declaration.
type sourceWindow struct {
	StartLine, EndLine int
	Symbol             string
	Body               string
}

// windowRequest is one file and the budget its quoted windows share.
type windowRequest struct {
	Path, Source, Task string
	Outline            fileoutline.Result
	BudgetTokens       int
	RankedSharePct     int
	WindowLines        int
}

// declaration is one place a window can start. EndLine is zero when nothing
// closes the declaration before the window's own limit.
type declaration struct {
	Kind, Name    string
	Line, EndLine int
}

// selectWindows quotes the declarations that best match the task until the
// budget is full. The ranked list takes a bounded share, so the rest is left
// for source text.
func selectWindows(req windowRequest) []sourceWindow {
	declarations, health := windowDeclarations(req)
	ranked := rankDeclarations(req.Path, req.Task, declarations)
	spent := tokenest.EstimateDefault(fmt.Sprintf("%s file %d %s %s %s",
		req.Path, sourceLineCount(req), health, req.Outline.Language, req.Outline.Source))
	rankedBudget := max(1, req.BudgetTokens*req.RankedSharePct/100)

	admitted := 0
	for _, d := range ranked {
		cost := tokenest.EstimateDefault(fmt.Sprintf("%s %s %s %d", req.Path, d.Kind, d.Name, d.Line))
		if spent+cost > req.BudgetTokens || (admitted > 0 && spent+cost > rankedBudget) {
			break
		}
		spent += cost
		admitted++
	}

	// A final newline ends the last line; it does not start another.
	lines := strings.Split(strings.TrimSuffix(req.Source, "\n"), "\n")
	var windows []sourceWindow
	for _, d := range ranked[:admitted] {
		window, ok := windowAt(d, lines, req.WindowLines)
		if !ok {
			continue
		}
		merged := mergeWindows(append(slices.Clone(windows), window))
		cost := windowTokens(req.Path, merged) - windowTokens(req.Path, windows)
		if spent+cost > req.BudgetTokens {
			continue
		}
		windows = merged
		spent += cost
	}
	return windows
}

func sourceLineCount(req windowRequest) int {
	if req.Outline.TotalLines > 0 {
		return req.Outline.TotalLines
	}
	return strings.Count(req.Source, "\n") + 1
}

func windowAt(d declaration, lines []string, limit int) (sourceWindow, bool) {
	if d.Line < 1 || d.Line > len(lines) {
		return sourceWindow{}, false
	}
	end := min(len(lines), d.Line+limit-1)
	if d.EndLine >= d.Line {
		end = min(end, d.EndLine)
	}
	return sourceWindow{
		StartLine: d.Line, EndLine: end, Symbol: d.Name,
		Body: hostmarker.FormatNumberedLines(lines[d.Line-1:end], d.Line),
	}, true
}

// mergeWindows joins windows that touch or overlap; the earliest one names the
// joined range.
func mergeWindows(windows []sourceWindow) []sourceWindow {
	slices.SortStableFunc(windows, func(a, b sourceWindow) int { return cmp.Compare(a.StartLine, b.StartLine) })
	out := windows[:1]
	for _, next := range windows[1:] {
		last := &out[len(out)-1]
		if next.StartLine > last.EndLine+1 {
			out = append(out, next)
			continue
		}
		if next.EndLine > last.EndLine {
			rows := strings.Split(next.Body, "\n")
			last.Body += "\n" + strings.Join(rows[last.EndLine+1-next.StartLine:], "\n")
			last.EndLine = next.EndLine
		}
	}
	return out
}

func windowTokens(path string, windows []sourceWindow) int {
	total := 0
	for _, w := range windows {
		total += tokenest.EstimateDefault(fmt.Sprintf("%s %d-%d %s\n%s", path, w.StartLine, w.EndLine, w.Symbol, w.Body))
	}
	return total
}

// rankDeclarations orders by match with the task, then by how much a
// declaration of that kind usually says about its file.
func rankDeclarations(path, task string, declarations []declaration) []declaration {
	docs := make([][]textrank.Field, len(declarations))
	for i, d := range declarations {
		docs[i] = []textrank.Field{{Text: path, Weight: 3}, {Text: d.Name + " " + d.Kind, Weight: 2}}
	}
	scores := textrank.FieldScores(task, docs, textrank.CodeOptions())
	for i, d := range declarations {
		scores[i] += declarationSalience(d)
	}
	out := make([]declaration, len(declarations))
	for i, index := range textrank.StableOrderByScore(scores) {
		out[i] = declarations[index]
	}
	return out
}

func declarationSalience(d declaration) float64 {
	switch strings.ToLower(d.Kind) {
	case "type", "class", "struct", "interface", "enum":
		return 0.4
	case "func", "function", "method", "def":
		return 0.3
	case "header", "section":
		if d.Line == 1 {
			return 0.4
		}
		return 0.2
	default:
		return 0
	}
}
