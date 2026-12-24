package tooloutput_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

func TestSpillOverlayPromoteProjectPreservesWorkerSpill(t *testing.T) {
	dir := t.TempDir()
	rel := tooloutput.PromoteSpillRelPath("job-1")
	abs := tooloutput.DiskPath(dir, rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	workerSpill := `{"job_id":"job-1","conflicts":[{"path":"a.go","base":"base body","primary":"primary body","branch":"branch body"}]}`
	if err := os.WriteFile(abs, []byte(workerSpill), 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	full := strings.Repeat("x", 8192) + `{"job_id":"job-1","conflicts":[{"path":"a.go"}]}`
	out := tooloutput.SpillWholeToolOutput(t.Context(), dir, tooloutput.Screened(full), 0)
	transcriptRel := tooloutput.ToolOutputSpillRelPath(full)
	if out.SpillPath != transcriptRel {
		t.Fatalf("spill = %q, want %q", out.SpillPath, transcriptRel)
	}
	got, err := os.ReadFile(abs)
	testutil.FailErr(t, "read file", err)
	if string(got) != workerSpill {
		t.Fatalf("worker spill overwritten: %q", string(got))
	}
}
