package evidence

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/pkg/api"
)

// Streams a recorded line can come from.
const (
	StreamStdout = "stdout"
	StreamStderr = "stderr"
)

// RecordedLine is one physical line of a recorded result.
type RecordedLine struct {
	// Number is the line's place in what the result said, so a cut leaves a
	// gap. The lines of stderr follow those of stdout.
	Number int64
	// Stream is empty for a result that is not the output of a command.
	Stream string
	Text   string
}

// RecordedLines returns the lines a result holds. complete is false when the
// result said more than was kept.
func (rec Record) RecordedLines() (lines []RecordedLine, complete bool) {
	// The record of a summary keeps only its task line.
	partial := rec.SourceTool == "summarize" && rec.Origin.Handle == ""
	complete = len(rec.Body) > 0 && !rec.Truncated && !partial
	if len(rec.Body) != 1 || !isProgramObservationTool(rec.SourceTool) || !strings.HasPrefix(rec.Body[0], programIDMarker) {
		return numberLines(bodyLines(rec.Body)), complete
	}
	content, result, ok := decodeProgramObservation(rec.Body[0])
	switch {
	case ok && result != nil:
		lines, whole := streamLines(*result)
		return lines, complete && whole
	case ok && !toolpresentation.CommandResultProjectsStreams(rec.SourceTool):
		return numberLines(textfile.SplitLines(content)), complete
	default:
		return nil, false
	}
}

// bodyLines returns the lines of a body kept in parts. A part starts a line, so
// an empty one is a blank line.
func bodyLines(body []string) []string {
	var lines []string
	for _, part := range body {
		if part == "" {
			lines = append(lines, "")
			continue
		}
		lines = append(lines, textfile.SplitLines(part)...)
	}
	return lines
}

func streamLines(result toolpresentation.CommandResult) (lines []RecordedLine, complete bool) {
	complete = true
	stdout, stderr := result.StreamLines()
	first := int64(1)
	for _, stream := range []struct {
		name  string
		lines []string
	}{{StreamStdout, stdout}, {StreamStderr, stderr}} {
		kept := numberLines(stream.lines)
		i := slices.IndexFunc(result.Windows, func(w api.CommandProgramOutputWindow) bool { return w.Stream == stream.name })
		if i < 0 {
			complete = complete && len(kept) == 0
			lines = appendStream(lines, stream.name, first, kept)
			first += int64(len(kept))
			continue
		}
		window := result.Windows[i]
		lines = appendStream(lines, stream.name, first, windowLines(window, kept))
		first += int64(window.TotalLines)
		// A mask that joined lines leaves fewer than the window counted.
		complete = complete && window.Complete && !window.Truncated && len(kept) == window.TotalLines
	}
	return lines, complete
}

func appendStream(lines []RecordedLine, stream string, first int64, kept []RecordedLine) []RecordedLine {
	for _, line := range kept {
		lines = append(lines, RecordedLine{Number: first + line.Number - 1, Stream: stream, Text: line.Text})
	}
	return lines
}

// windowLines gives the lines of a stream the numbers they had and leaves out
// the notice that stands for what the window omits.
func windowLines(window api.CommandProgramOutputWindow, kept []RecordedLine) []RecordedLine {
	if !window.Truncated {
		return kept
	}
	head, tail := window.TotalLines, 0
	if window.OmittedBytes > 0 {
		head, tail = window.HeadEndLine, window.TotalLines-window.TailStartLine+1
	}
	if head < 0 || tail < 0 || head+tail > len(kept) {
		return nil
	}
	lines := slices.Clone(kept[:head])
	for i, line := range kept[len(kept)-tail:] {
		lines = append(lines, RecordedLine{Number: int64(window.TailStartLine + i), Text: line.Text})
	}
	return lines
}

func numberLines(text []string) []RecordedLine {
	lines := make([]RecordedLine, len(text))
	for i, line := range text {
		lines[i] = RecordedLine{Number: int64(i + 1), Text: line}
	}
	return lines
}
