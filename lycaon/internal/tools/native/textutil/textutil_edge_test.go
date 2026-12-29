//go:build darwin || linux

package textutil

import (
	"io"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
)

func TestSeqHexFloatFormat(t *testing.T) {
	h := newHarness(t)
	lower := h.run("seq -f %a 1 2", "")
	lower.expectOutput(t, "seq -f %a", "0x1p+00\n0x1p+01\n", 0)
	if strings.Contains(lower.stdout, "%!") {
		t.Fatalf("seq -f %%a printed Go format error: %q", lower.stdout)
	}
	upper := h.run("seq -f %A 1 2", "")
	upper.expectOutput(t, "seq -f %A", "0X1P+00\n0X1P+01\n", 0)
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
