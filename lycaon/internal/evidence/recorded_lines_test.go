package evidence

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func programRecord(t *testing.T, tool, stdout, stderr string, windows ...api.CommandProgramOutputWindow) Record {
	t.Helper()
	status := 0
	receipt := &api.CommandProgramReceipt{ID: "program-1", ParentReceiptID: "invocation-1", State: api.CommandProgramStateCompleted, StatusCode: &status}
	content, err := json.Marshal(map[string]any{
		"program_id": receipt.ID, "state": receipt.State, "status": status, "stdout": stdout, "stderr": stderr, "outputs": windows,
	})
	testutil.FailErr(t, "encode outcome", err)
	return BuildProgramObservation(tool, receipt, string(content))
}

func TestRecordedLinesKeepTheirPlace(t *testing.T) {
	window := func(stream string, total int, complete bool) api.CommandProgramOutputWindow {
		return api.CommandProgramOutputWindow{Stream: stream, TotalLines: total, Complete: complete, Truncated: !complete}
	}
	cut := window("stdout", 9, false)
	cut.Complete, cut.OmittedBytes, cut.HeadEndLine, cut.TailStartLine = true, 40, 2, 8
	noHead := cut
	noHead.HeadEndLine = 0
	stopped := programRecord(t, "command", "a\nb\nnotice\n", "", window("stdout", 2, false))
	overCap := programRecord(t, "command", strings.Repeat("line\n", EvidenceCaptureBodyCapBytes/5+10), "")
	roots := CitationRoots{ProjectDir: "/project"}
	for name, tc := range map[string]struct {
		rec      Record
		want     []string
		complete bool
	}{
		"both streams":           {programRecord(t, "command", "a\n\nb", "c\n", window("stdout", 3, true), window("stderr", 1, true)), []string{"1 stdout a", "2 stdout ", "3 stdout b", "4 stderr c"}, true},
		"silent":                 {programRecord(t, "command", "", ""), nil, true},
		"cut in the middle":      {programRecord(t, "command", "a\nb\nnotice\nh\ni\n", "c", cut, window("stderr", 1, true)), []string{"1 stdout a", "2 stdout b", "8 stdout h", "9 stdout i", "10 stderr c"}, false},
		"cut from the first":     {programRecord(t, "command", "notice\nh\ni\n", "", noHead), []string{"8 stdout h", "9 stdout i"}, false},
		"stopped early":          {stopped, []string{"1 stdout a", "2 stdout b"}, false},
		"window of another text": {programRecord(t, "command", "a", "", cut), nil, false},
		"lines joined":           {programRecord(t, "command", "a\nc\n", "", window("stdout", 3, true)), []string{"1 stdout a", "2 stdout c"}, false},
		"no window":              {programRecord(t, "command", "a", ""), []string{"1 stdout a"}, false},
		"check":                  {programRecord(t, "verify", "ok", "", window("stdout", 1, true)), []string{"1 stdout ok"}, true},
		"over the cap":           {overCap, nil, false},
		"program without output": {BuildProgramHTTPRecord(roots, ProgramHTTPProvenance{ProgramID: "program-1", ObservedURLs: []string{"https://example.com/a"}}), nil, false},
		"another tool":           {Record{SourceTool: "read", Body: []string{"a\nb\n"}}, []string{"1  a", "2  b"}, true},
		"a body in parts":        {Record{SourceTool: "read", Body: []string{"a\n", "", "b", ""}}, []string{"1  a", "2  ", "3  b", "4  "}, true},
	} {
		lines, complete := tc.rec.RecordedLines()
		var got []string
		for _, line := range lines {
			got = append(got, fmt.Sprintf("%d %s %s", line.Number, line.Stream, line.Text))
		}
		if !slices.Equal(got, tc.want) || complete != tc.complete {
			t.Errorf("%s = %q, complete %v; want %q, %v", name, got, complete, tc.want, tc.complete)
		}
	}
}
