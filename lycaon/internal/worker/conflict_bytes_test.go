package worker

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	lf   = "\n"
	crlf = "\r\n"
)

// textLine is one line of a file with the ending it has on disk.
type textLine struct{ body, end string }

// lineEndStyles are the ways the lines of a file can end.
func lineEndStyles() map[string][]textLine {
	bodies := []string{"one", "two", "three", "four", "five 世界", "six", "seven", "eight", "nine"}
	styles := map[string][]textLine{}
	for name, ends := range map[string][]string{"lf": {lf}, "crlf": {crlf}, "mixed": {crlf, lf, crlf}} {
		var lines []textLine
		for i, body := range bodies {
			lines = append(lines, textLine{body, ends[i%len(ends)]})
		}
		styles[name] = lines
		open := append([]textLine(nil), lines...)
		open[len(open)-1].end = ""
		styles[name+" without a last line end"] = open
	}
	return styles
}

// newLineEnd is the ending that a line gets which the file did not have.
func newLineEnd(lines []textLine) string {
	for _, line := range lines {
		if line.end == lf {
			return lf
		}
	}
	return crlf
}

// changeLine replaces one line, counted from 1, and keeps the ending of the last one it had.
func changeLine(lines []textLine, number int, bodies ...string) []textLine {
	out := append([]textLine(nil), lines[:number-1]...)
	for _, body := range bodies {
		out = append(out, textLine{body, newLineEnd(lines)})
	}
	if lines[number-1].end == "" {
		out[len(out)-1].end = ""
	}
	return append(out, lines[number:]...)
}

func endLinesWith(lines []textLine, end string) []textLine {
	out := append([]textLine(nil), lines...)
	for i := range out {
		if out[i].end != "" {
			out[i].end = end
		}
	}
	return out
}

func joinTextLines(lines []textLine) string {
	var text strings.Builder
	for _, line := range lines {
		text.WriteString(line.body + line.end)
	}
	return text.String()
}

// conflictCase is one file that the project and the worker both changed. A nil version is absent.
type conflictCase struct {
	name                  string
	base, project, worker []textLine
	// line is where the two meet.
	line int
}

func conflictCases(base []textLine) []conflictCase {
	last := len(base)
	other := crlf
	if newLineEnd(base) == crlf {
		other = lf
	}
	project := changeLine(base, 1, "project first")
	return []conflictCase{
		{"both change a line and the worker another", base, changeLine(project, 5, "project"), changeLine(changeLine(base, 8, "worker eight"), 5, "worker"), 5},
		{"both change a line", base, changeLine(project, 5, "project"), changeLine(base, 5, "worker"), 5},
		{"both change the last line", base, changeLine(project, last, "project"), changeLine(base, last, "worker"), last},
		{"project changes the line ends", base, endLinesWith(base, other), changeLine(base, 5, "worker"), 5},
		{"worker changes the line ends", base, changeLine(project, 5, "project"), endLinesWith(base, other), 5},
		{"worker deletes the file", base, project, nil, 5},
		{"project deletes the file", base, nil, changeLine(base, 5, "worker"), 5},
		{"both add the file", nil, project, changeLine(base, 5, "worker"), 5},
	}
}

// besideTheConflict is the project's file with each run of lines that only the worker changed.
func (c conflictCase) besideTheConflict() []textLine {
	out := append([]textLine(nil), c.project...)
	if c.base == nil || c.worker == nil {
		return out
	}
	for from := 0; from < len(c.base); from++ {
		to, alone := from, true
		for ; to < len(c.base) && c.worker[to] != c.base[to]; to++ {
			alone = alone && c.project[to] == c.base[to]
		}
		if alone {
			copy(out[from:to], c.worker[from:to])
		}
		from = to
	}
	return out
}

func writeVersion(t *testing.T, file string, lines []textLine, encoding string) {
	t.Helper()
	if lines == nil {
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			testutil.FailErr(t, "delete version", err)
		}
		return
	}
	testutil.FailErr(t, "write version", os.WriteFile(file, testutil.EncodeTextFixture(t, joinTextLines(lines), encoding), 0o644))
}

// conflictFile is a conflict case written in one encoding, with what solving it leaves.
type conflictFile struct {
	conflictCase
	path, encoding string
	resolution     api.WorkerPromoteResolution
	want           []textLine
}

func conflictResult(t *testing.T, files []conflictFile) (*MergeService, string, string) {
	t.Helper()
	source := t.TempDir()
	for _, file := range files {
		if file.base != nil {
			writeVersion(t, filepath.Join(source, file.path), file.base, file.encoding)
		}
	}
	service, id := completedWorkerResult(t, source, func(branch string) {
		for _, file := range files {
			writeVersion(t, filepath.Join(branch, file.path), file.worker, file.encoding)
		}
	})
	for _, file := range files {
		writeVersion(t, filepath.Join(source, file.path), file.project, file.encoding)
	}
	return service, id, source
}

func checkLanded(t *testing.T, source string, file conflictFile, want []textLine) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(source, file.path))
	if want == nil {
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the file is there: %q, %v", file.path, got, err)
		}
		return
	}
	if raw := testutil.EncodeTextFixture(t, joinTextLines(want), file.encoding); err != nil || !bytes.Equal(got, raw) {
		t.Errorf("%s: landed %q, %v, want %q", file.path, got, err, raw)
	}
}

// Solving a conflict changes the lines that were part of it. Every other byte stays, however the
// lines end, in whatever encoding the file is, and whichever way the conflict is solved.
func TestSolvingAConflictKeepsEveryOtherByte(t *testing.T) {
	merged := []string{"merged", "lines"}
	var files []conflictFile
	resolutions := map[string]api.WorkerPromoteResolution{}
	for style, base := range lineEndStyles() {
		for _, encoding := range testutil.SelfIdentifyingTextEncodings() {
			for _, conflict := range conflictCases(base) {
				add := func(way string, resolution api.WorkerPromoteResolution, want []textLine) {
					path := strings.ReplaceAll(strings.Join([]string{conflict.name, way, style, encoding}, "-")+".txt", " ", "_")
					resolution.Path = path
					resolutions[path] = resolution
					files = append(files, conflictFile{conflict, path, encoding, resolution, want})
				}
				add("ours", api.WorkerPromoteResolution{Action: api.WorkerPromoteResolutionActionKeepOurs}, conflict.project)
				add("drop", api.WorkerPromoteResolution{Action: api.WorkerPromoteResolutionActionDrop}, conflict.project)
				add("theirs", api.WorkerPromoteResolution{Action: api.WorkerPromoteResolutionActionKeepTheirs}, conflict.worker)
				kept := conflict.project
				if kept == nil {
					kept = conflict.worker
				}
				want := changeLine(kept, conflict.line, merged...)
				// A reader of the file gives its text back with plain line feeds.
				add("content", api.WorkerPromoteResolution{Action: api.WorkerPromoteResolutionActionKeepBoth, Content: strings.ReplaceAll(joinTextLines(want), crlf, lf)}, want)
				if conflict.project != nil {
					want = changeLine(conflict.besideTheConflict(), conflict.line, merged...)
					add("lines", api.WorkerPromoteResolution{Hunks: []api.WorkerPromoteHunkResolution{
						{StartLine: conflict.line, EndLine: conflict.line, Content: strings.Join(merged, lf)},
					}}, want)
				}
			}
		}
	}
	service, id, source := conflictResult(t, files)
	in := api.PromoteOverlayInput{}
	for _, file := range files {
		in.Resolutions = append(in.Resolutions, resolutions[file.path])
	}
	out, err := service.PromoteOverlay(t.Context(), "parent", id, in)
	testutil.FailErr(t, "land the solved conflicts", err)
	if out.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("status = %q", out.Status)
	}
	for _, file := range files {
		checkLanded(t, source, file, file.want)
	}
}

// A conflict is solved by whoever lands the result. One that nobody solved stops the landing, and
// every file stays as the project has it.
func TestAnUnsolvedConflictLandsNothing(t *testing.T) {
	var files []conflictFile
	for style, base := range lineEndStyles() {
		for _, conflict := range conflictCases(base) {
			path := strings.ReplaceAll(conflict.name+"-"+style+".txt", " ", "_")
			files = append(files, conflictFile{conflictCase: conflict, path: path, encoding: "utf-8"})
		}
	}
	service, id, source := conflictResult(t, files)
	for _, unsolved := range files {
		in := api.PromoteOverlayInput{}
		for _, file := range files {
			if file.path != unsolved.path {
				in.Resolutions = append(in.Resolutions, api.WorkerPromoteResolution{Path: file.path, Action: api.WorkerPromoteResolutionActionKeepTheirs})
			}
		}
		out, err := service.PromoteOverlay(t.Context(), "parent", id, in)
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != policycode.OverlayPromoteConflict {
			t.Fatalf("%s: landed without a solution: status %q, %v", unsolved.path, out.Status, err)
		}
		for _, file := range files {
			checkLanded(t, source, file, file.project)
		}
	}
}

// A part that gives only its first line is that one line. One that gives no
// usable line reaches the merge, which refuses it, and is not left out unsaid.
func TestEveryGivenPartOfASolutionIsRead(t *testing.T) {
	got := parsePromoteHunkResolutions([]any{
		map[string]any{"start_line": float64(3), "content": "one line"},
		map[string]any{"start_line": float64(5), "end_line": float64(7), "content": "three lines"},
		map[string]any{"content": "nowhere"},
	})
	want := []api.WorkerPromoteHunkResolution{
		{StartLine: 3, EndLine: 3, Content: "one line"},
		{StartLine: 5, EndLine: 7, Content: "three lines"},
		{Content: "nowhere"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("read %+v, want %+v", got, want)
	}
	file := checkpoint.FileVersion{Exists: true, Body: []byte("a\nb\n")}
	if body, err := checkpoint.ResolveFile(file, file, file, []checkpoint.LineReplacement{{Content: "nowhere"}}); err == nil {
		t.Fatalf("a part without a line was placed: %q", body)
	}
}
