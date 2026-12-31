package literal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// pipedStdin is stdin from a producer whose bytes [0,len) map to source
// bytes [100,100+len) of one capture.
type pipedStdin struct {
	io.Reader
	length int64
}

func (pipedStdin) Close() error { return nil }

func (p pipedStdin) SettledSourceMappings(context.Context) ([]toolcontract.StreamSourceMapping, error) {
	digest := sha256.Sum256(bytes.Repeat([]byte{'x'}, 200))
	pin := toolcontract.SourcePin{SourceID: "piped-source", Revision: "piped-revision", Representation: toolcontract.LogicalUTF8LF, SHA256: hex.EncodeToString(digest[:]), StartByte: 0, EndByte: 200}
	return []toolcontract.StreamSourceMapping{{Source: pin, SourceStartByte: 100, SourceEndByte: 100 + p.length, OutputStartByte: 0, OutputEndByte: p.length}}, nil
}

func newPipedStdin(text string) pipedStdin {
	return pipedStdin{Reader: strings.NewReader(text), length: int64(len(text))}
}

// sourceRanges lists each mapping as output and source byte ranges.
func sourceRanges(mappings []toolcontract.StreamSourceMapping) [][4]int64 {
	out := make([][4]int64, len(mappings))
	for i, m := range mappings {
		out[i] = [4]int64{m.OutputStartByte, m.OutputEndByte, m.SourceStartByte, m.SourceEndByte}
	}
	return out
}

// A stage that copies whole lines of mapped stdin keeps the producer's source,
// also beside a printed number. A byte window may split a character and stays
// unmapped, as does rewritten text.
func TestHeadAndTailCarryPipedStdinMappings(t *testing.T) {
	const text = "alpha\nbeta\ngamma\n"
	for _, c := range []struct {
		argv []string
		want [][4]int64
	}{
		{[]string{"head", "-n", "2"}, [][4]int64{{0, 11, 100, 111}}},
		{[]string{"tail", "-n", "1"}, [][4]int64{{0, 6, 111, 117}}},
		{[]string{"head", "-c", "3"}, [][4]int64{}},
		{[]string{"nl", "-ba"}, [][4]int64{{7, 13, 100, 106}, {20, 25, 106, 111}, {32, 38, 111, 117}}},
		{[]string{"cat", "-n"}, [][4]int64{{7, 13, 100, 106}, {20, 25, 106, 111}, {32, 38, 111, 117}}},
		{[]string{"cat", "-E"}, [][4]int64{}},
	} {
		h := newHarness(t, nil)
		memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 1 << 20})
		testutil.FailErr(t, "program memory", err)
		h.owners.Revisions.Memory = memory
		var stdout mappingBuffer
		streams := commandprogram.Streams{Input: newPipedStdin(text), Output: &stdout, Error: &bytes.Buffer{}}
		if _, err := h.owners.Invoke(t.Context(), h.tc, mustPaths(t, h), requestFor(h, c.argv...), streams); err != nil {
			t.Fatalf("%v: %v", c.argv, err)
		}
		if got := sourceRanges(stdout.mappings); fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Fatalf("%v printed %q with mappings %v, want %v", c.argv, stdout.String(), got, c.want)
		}
	}
}

type limitedMappingOutput struct {
	mappingBuffer
	remaining int
	failure   error
}

func (out *limitedMappingOutput) Write(data []byte) (int, error) {
	allowed := min(out.remaining, len(data))
	n, _ := out.mappingBuffer.Write(data[:allowed])
	out.remaining -= n
	if n != len(data) {
		return n, out.failure
	}
	return n, nil
}

func TestHeadMapsOnlyThePrefixTheNextStageAccepts(t *testing.T) {
	h := newHarness(t, nil)
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 1 << 20})
	testutil.FailErr(t, "program memory", err)
	h.owners.Revisions.Memory = memory
	stdout := limitedMappingOutput{remaining: len("alpha\nbe"), failure: commandprogram.ErrConsumerClosed}
	streams := commandprogram.Streams{Input: newPipedStdin("alpha\nbeta\ngamma\n"), Output: &stdout, Error: &bytes.Buffer{}}
	result, err := h.owners.Invoke(t.Context(), h.tc, mustPaths(t, h), requestFor(h, "head", "-n", "2"), streams)
	if !errors.Is(err, commandprogram.ErrConsumerClosed) || result.PublicationEligible {
		t.Fatalf("closing the next stage returned %+v, %v", result, err)
	}
	want := [][4]int64{{0, 8, 100, 108}}
	if got := sourceRanges(stdout.mappings); stdout.String() != "alpha\nbe" || !slices.Equal(got, want) {
		t.Fatalf("delivered %q with mappings %v, want alpha followed by the accepted prefix of beta with mappings %v", stdout.String(), got, want)
	}
	if used := memory.InUse(); used != (toolcontract.ProgramMemoryUsage{}) {
		t.Fatalf("mapping state not released: %+v", used)
	}
}

type failedMappingOutput struct {
	bytes.Buffer
	failure error
}

func (out *failedMappingOutput) RecordSourceMapping(toolcontract.StreamSourceMapping) error {
	return out.failure
}

func TestLiteralDoesNotPublishWhenTheOutputRejectsSourceMappings(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{name: "file capture", argv: []string{"cat", "input"}},
		{name: "piped line window", argv: []string{"head", "-n", "1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, map[string]string{"input": "alpha\n"})
			memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 1 << 20})
			testutil.FailErr(t, "program memory", err)
			h.owners.Revisions.Memory = memory
			stdout := failedMappingOutput{failure: errors.New("output could not retain the source mapping")}
			streams := commandprogram.Streams{Input: newPipedStdin("alpha\nbeta\n"), Output: &stdout, Error: &bytes.Buffer{}}
			result, err := h.owners.Invoke(t.Context(), h.tc, mustPaths(t, h), requestFor(h, tc.argv...), streams)
			if !errors.Is(err, stdout.failure) || result.Terminal != toolcontract.ProducerFailed || result.PublicationEligible || stdout.String() != "alpha\n" {
				t.Fatalf("mapping rejection returned %+v, %v and output %q", result, err, stdout.String())
			}
			if used := memory.InUse(); used != (toolcontract.ProgramMemoryUsage{}) {
				t.Fatalf("mapping state not released: %+v", used)
			}
		})
	}
}

func TestHeadReleasesStdinMappingsWhenWritingFails(t *testing.T) {
	h := newHarness(t, nil)
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 1 << 20})
	testutil.FailErr(t, "program memory", err)
	h.owners.Revisions.Memory = memory
	stdout := limitedMappingOutput{remaining: len("alpha\n"), failure: io.ErrUnexpectedEOF}
	streams := commandprogram.Streams{Input: newPipedStdin("alpha\nbeta\n"), Output: &stdout, Error: &bytes.Buffer{}}
	result, err := h.owners.Invoke(t.Context(), h.tc, mustPaths(t, h), requestFor(h, "head", "-n", "2"), streams)
	if !errors.Is(err, stdout.failure) || result.PublicationEligible || stdout.String() != "alpha\n" || len(stdout.mappings) != 0 {
		t.Fatalf("failed write returned %+v, %v, output %q and mappings %v", result, err, stdout.String(), stdout.mappings)
	}
	if used := memory.InUse(); used != (toolcontract.ProgramMemoryUsage{}) {
		t.Fatalf("mapping state not released: %+v", used)
	}
}
