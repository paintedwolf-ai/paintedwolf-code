package policyfacts

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

func TestPythonPlaceCopyQuotesFileNames(t *testing.T) {
	_, display, _ := projectPythonReferencePlaces([]guidance.PythonReferencePlaces{{ExecutionID: "run", Places: []pythonruntime.ReferencePlace{
		{Kind: "file", Path: "stdout", Count: 1}, {Kind: "stdout", Count: 1}, {Kind: "file", Path: "line\nbreak", Count: 1}, {Kind: "file", Path: `a" (3), "b`, Count: 1}, {Kind: "stderr", Count: 2},
	}}})
	if display != `stdout (1), stderr (2), "a\" (3), \"b" (1), "line\nbreak" (1), "stdout" (1)` {
		t.Fatal("file paths were not independently quoted in the rendered observation")
	}
}

func TestPythonReferencePlaceCap(t *testing.T) {
	for _, total := range []int{16, 17} {
		t.Run(strconv.Itoa(total), func(t *testing.T) {
			places := []pythonruntime.ReferencePlace{{Kind: "stderr", Count: 2}, {Kind: "stdout", Count: 1}}
			for n := total - 3; n >= 0; n-- {
				places = append(places, pythonruntime.ReferencePlace{Kind: "file", Path: fmt.Sprintf("file-%02d", n), Count: 1})
			}
			rows, display, got := projectPythonReferencePlaces([]guidance.PythonReferencePlaces{{Places: places}})
			if len(rows) != 16 || got != total || rows[0]["kind"] != "stdout" || rows[1]["kind"] != "stderr" {
				t.Fatal("stream ordering or place limit changed")
			}
			for i, row := range rows[2:] {
				if row["path"] != fmt.Sprintf("file-%02d", i) {
					t.Fatal("file ordering or membership changed")
				}
			}
			if total == 16 && strings.Contains(display, "omitted") || total == 17 && !strings.HasSuffix(display, "(17 places total, 1 omitted)") {
				t.Fatal("omission display disagrees with place total")
			}
		})
	}
}

func TestPythonReferencePlaceScreenedLabelTie(t *testing.T) {
	places := []pythonruntime.ReferencePlace{
		{Kind: "file", Path: "redacted", PathID: [32]byte{2}, Count: 4},
		{Kind: "file", Path: "redacted", PathID: [32]byte{1}, Count: 2},
		{Kind: "file", Path: "redacted", PathID: [32]byte{1}, Count: 1},
	}
	rows, display, total := projectPythonReferencePlaces([]guidance.PythonReferencePlaces{{Places: places}})
	if total != 2 || len(rows) != 2 || rows[0]["count"] != 3 || rows[1]["count"] != 4 || display != `"redacted" (3), "redacted" (4)` {
		t.Fatal("distinct screened files were combined or tie order changed")
	}
}

func TestBoundPythonPlacePath(t *testing.T) {
	multi := strings.Repeat("a", 92) + "界" + strings.Repeat("b", 5)
	for _, tc := range []struct{ name, path, want string }{
		{"one below byte bound", strings.Repeat("z", 95), strings.Repeat("z", 95)},
		{"one above byte bound", strings.Repeat("z", 97), strings.Repeat("z", 93) + "…"},
		{"exact byte bound", strings.Repeat("z", 96), strings.Repeat("z", 96)},
		{"cut inside rune", multi, strings.Repeat("a", 92) + "…"},
		{"quoted control bytes", strings.Repeat("\x01", 120), strings.Repeat("\x01", 93) + "…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bounded := boundPythonPlacePath(tc.path)
			if bounded != tc.want || len(bounded) > 96 || !utf8.ValidString(bounded) {
				t.Fatal("invalid path boundary")
			}
			rows, display, _ := projectPythonReferencePlaces([]guidance.PythonReferencePlaces{{Places: []pythonruntime.ReferencePlace{{Kind: "file", Path: tc.path, Count: 1}}}})
			if len(rows) != 1 || rows[0]["path"] != bounded || display != strconv.Quote(bounded)+" (1)" {
				t.Fatal("rendered filename disagrees with its bounded structured place")
			}
		})
	}
}
