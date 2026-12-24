package tooloutput

import (
	"os"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/zstdcodec"
)

func TestSpillToolOutputWritesInJailFile(t *testing.T) {
	dir := t.TempDir()
	content := strings.Repeat("x", 200)
	out := SpillToolOutput(t.Context(), dir, Screened(content), 0)
	if !IsAgentWireSpillRel(out.SpillPath) || !strings.HasPrefix(out.SpillPath, ToolOutputSpillDir+"/") {
		t.Fatalf("spill path %q is not a tool-output wire rel", out.SpillPath)
	}
	raw, err := os.ReadFile(DiskPath(dir, out.SpillPath))
	testutil.FailErr(t, "read spill", err)
	data, err := zstdcodec.Decompress(raw)
	testutil.FailErr(t, "decompress spill", err)
	if string(data) != content {
		t.Fatalf("spill content mismatch")
	}
}

func TestSpillToolOutputRefusesWithoutRecoveryStorage(t *testing.T) {
	content := strings.Repeat("y", 200)
	out := SpillToolOutput(t.Context(), "", Screened(content), 0)
	if out.RejectCode.String() != policycode.ToolOutputSpillUnavailable.String() || out.SpillPath != "" {
		t.Fatalf("unrecoverable output was delivered: %+v", out)
	}
}
