//go:build darwin || linux

package textutil

import (
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestSeqHexFloatFormat(t *testing.T) {
	h := newHarness(t)
	lower := h.run("seq -f %a 1 2", "")
	lower.expectOutput(t, "seq -f %a", "0x1p+0\n0x1p+1\n", 0)
	if strings.Contains(lower.stdout, "%!") {
		t.Fatalf("seq -f %%a printed Go format error: %q", lower.stdout)
	}
	upper := h.run("seq -f %A 1 2", "")
	upper.expectOutput(t, "seq -f %A", "0X1P+0\n0X1P+1\n", 0)
	h.run("seq -f %10a 1 1", "").expectOutput(t, "seq -f %10a", "    0x1p+0\n", 0)
	h.run("seq -f %-10a 1 1", "").expectOutput(t, "seq -f %-10a", "0x1p+0    \n", 0)
	h.run("seq -f %010a 1 1", "").expectOutput(t, "seq -f %010a", "0x00001p+0\n", 0)
}

func TestSeqFormatFieldLimit(t *testing.T) {
	h := newHarness(t)
	const limit = 32 << 10
	over := limit + 1
	for _, cmd := range []string{
		fmt.Sprintf("seq -f %%%da 1 1", over),
		fmt.Sprintf("seq -f %%%df 1 1", over),
		fmt.Sprintf("seq -f %%.%de 1 1", over),
	} {
		r := h.run(cmd, "")
		r.expectRefusal(t, cmd, "COMMAND_OPERAND_INVALID")
		reject := toolrejection.AsToolReject(r.err)
		if reject == nil || !strings.Contains(fmt.Sprint(reject.Data["expected"]), fmt.Sprintf("%d", limit)) {
			t.Fatalf("%s refusal %+v does not name limit %d", cmd, reject, limit)
		}
	}
	atLimit := h.run(fmt.Sprintf("seq -f %%%da 1 1", limit), "")
	want := strings.Repeat(" ", limit-len("0x1p+0")) + "0x1p+0\n"
	atLimit.expectOutput(t, "seq -f at width limit", want, 0)
}

func TestSedReadLineMatchesGNUSedAcrossDelimiters(t *testing.T) {
	cases := []struct {
		name  string
		rf    string
		nul   bool
		stdin string
		want  string
	}{
		{"nl_term_with_z", "l1\nl2\n", true, "x\x00y\x00", "x\x00l1\nl2\ny\x00"},
		{"nl_term_normal", "l1\nl2\n", false, "x\ny\n", "x\nl1\ny\nl2\n"},
		{"nl_unterm_with_z", "l1\nl2", true, "x\x00y\x00", "x\x00l1\nl2y\x00"},
		{"nl_unterm_normal", "l1\nl2", false, "x\ny\n", "x\nl1\ny\nl2"},
		{"nul_term_with_z", "l1\x00l2\x00", true, "x\x00y\x00", "x\x00l1\x00y\x00l2\x00"},
		{"nul_term_normal", "l1\x00l2\x00", false, "x\ny\n", "x\nl1\x00l2\x00y\n"},
		{"nul_unterm_with_z", "l1\x00l2", true, "x\x00y\x00", "x\x00l1\x00y\x00l2"},
		{"nul_unterm_normal", "l1\x00l2", false, "x\ny\n", "x\nl1\x00l2y\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.seed("rf", tc.rf)
			cmd := "sed 'R rf'"
			if tc.nul {
				cmd = "sed -z 'R rf'"
			}
			h.run(cmd, tc.stdin).expectOutput(t, tc.name, tc.want, 0)
		})
	}
}

func TestSedWriteFileKeepsEarlierFilesOnPartialMissingInput(t *testing.T) {
	h := newHarness(t)
	h.seed("good.txt", "x1\ny1\n")
	h.seed("out", "keep\n")
	r := h.run("sed -n '/x/w out' good.txt missing.txt", "")
	r.expectOutput(t, "sed w partial missing", "", 2)
	if got := h.read("out"); got != "x1\n" {
		t.Fatalf("out after partial missing input = %q, want %q", got, "x1\n")
	}
}

type countingLineReader struct {
	line      string
	remaining int
	offset    int
	linesRead int
}

func (r *countingLineReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := copy(p, r.line[r.offset:])
	r.offset += n
	if r.offset >= len(r.line) {
		r.offset = 0
		r.remaining--
		r.linesRead++
	}
	return n, nil
}

func TestPasteSerialStreamsWithoutUnboundedBuffering(t *testing.T) {
	h := newHarness(t)
	h.owners.limits["stream_throughput_bytes"] = 64
	request, release := h.bind("paste -s -d ,")
	defer release()
	input := &countingLineReader{line: "abcd\n", remaining: 2000}
	streams := commandprogram.Streams{Input: io.NopCloser(input), Output: io.Discard, Error: io.Discard}
	_, err := h.owners.Builtins(h.ports())["paste"].Invoke(t.Context(), request, streams)
	if err == nil {
		t.Fatal("paste -s did not enforce stream throughput limit")
	}
	if input.linesRead > 500 {
		t.Fatalf("paste -s read %d lines before hitting 64-byte output limit; buffered whole input", input.linesRead)
	}
}

func TestXargsReplaceEnforcesMaxCharsFlag(t *testing.T) {
	h := newHarness(t)
	h.nested = &batchLog{}
	h.run("xargs -I {} -s 10 echo {}", "1234567890\n").expectRefusal(t, "xargs -I with -s", "COMMAND_LIMIT_EXCEEDED")
}
