package textutil

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestSedScriptFilesAndBackupDoNotGatherWholeInputs(t *testing.T) {
	h := newHarness(t)
	h.owners.Revisions.Memory = h.memory
	h.owners.limits["whole_file_bytes"] = 8
	h.seed("extra", "first\x00\xff\nsecond\nthird\n")
	reached := h.run("sed -n 'r extra'", "trigger\n")
	reached.expectOutput(t, "raw script file", "first\x00\xff\nsecond\nthird\n", 0)
	if len(h.pins.executions[reached.execution]) != 1 || h.pins.executions[reached.execution][0].Path != "extra" {
		t.Fatalf("reached script file pins %+v, want extra", h.pins.executions[reached.execution])
	}
	h.run("sed -n 'R extra'", "one\ntwo\nthree\n").expectOutput(t, "record script file", "first\x00\xff\nsecond\nthird\n", 0)
	// An unreached r file — whether existing or outside the workspace — is
	// neither accessed nor pinned until reached.
	unreached := h.run("sed -n 'Q;r extra'", "trigger\n")
	unreached.expectOutput(t, "unreached existing file", "", 0)
	if len(h.pins.executions[unreached.execution]) != 0 {
		t.Fatalf("unreached existing script file gained revision pins %+v", h.pins.executions[unreached.execution])
	}
	unreachedOutside := h.run("sed -n 'Q;r ../outside'", "trigger\n")
	unreachedOutside.expectOutput(t, "unreached outside file", "", 0)
	if len(h.pins.executions[unreachedOutside.execution]) != 0 {
		t.Fatalf("unreached outside script file gained revision pins %+v", h.pins.executions[unreachedOutside.execution])
	}
	reachedOutside := h.run("sed -n 'r ../outside'", "trigger\n")
	if reachedOutside.err == nil || reachedOutside.result.Terminal != toolcontract.ProducerRefused {
		t.Fatalf("reached outside script file was not refused: result=%+v err=%v", reachedOutside.result, reachedOutside.err)
	}
	if len(h.pins.executions[reachedOutside.execution]) != 0 {
		t.Fatalf("refused outside script file gained revision pins %+v", h.pins.executions[reachedOutside.execution])
	}
	h.seed("original", "aaaaaaaaaaaaaaaa\nbbbbbbbbbbbbbbbb\n")
	h.run("sed -i.bak 's/a/A/g' original", "").expectOutput(t, "streamed original backup", "", 0)
	if h.read("original.bak") != "aaaaaaaaaaaaaaaa\nbbbbbbbbbbbbbbbb\n" || h.read("original") != "AAAAAAAAAAAAAAAA\nbbbbbbbbbbbbbbbb\n" {
		t.Fatal("backup replay lost original or edited bytes")
	}
	if h.memory.InUse().Working != 0 {
		t.Fatal("script file or backup retained working storage")
	}
	h.owners.limits["record_bytes"] = 8
	h.seed("wide", strings.Repeat("x", 16)+"\n")
	reject := h.run("sed -n 'R wide'", "trigger\n").expectRefusal(t, "script record bound", "COMMAND_LIMIT_EXCEEDED")
	if reject.Data["limit_id"] != "record_bytes" || reject.Data["maximum"] != int64(8) || reject.Data["observed"] != int64(16) {
		t.Fatalf("script record facts %+v", reject.Data)
	}
	testutil.FailErr(t, "close operation spills", h.spills.Close())
}
