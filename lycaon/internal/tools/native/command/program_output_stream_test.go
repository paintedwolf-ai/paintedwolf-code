package command

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/iotest"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func sedStreamAdmittedReach(t testing.TB) toolreach.Request {
	t.Helper()
	return promptstest.StockToolReach(t, toolreach.ProgramTool).WithPrograms(func(name string) bool {
		return name == "sed"
	})
}

type outputSpillAccount struct{ held int64 }

func (a *outputSpillAccount) ReserveSpill(_ context.Context, n int64) (func(), error) {
	a.held += n
	return func() { a.held -= n }, nil
}

func TestProgramStreamPreservesBytesAndSnapshotBeyondFormerCeiling(t *testing.T) {
	account := &outputSpillAccount{}
	stream := newProgramStream(t.Context(), 32<<20, account, nil)
	defer stream.Close()
	chunk := bytes.Repeat([]byte("test-result\n"), 4096)
	var written int64
	for written < 20<<20 {
		n, err := stream.Write(chunk)
		testutil.FailErr(t, "stage output", err)
		written += int64(n)
	}
	snapshot := stream.snapshot(t)
	testutil.FailErr(t, "write after snapshot", func() error { _, err := stream.Write([]byte("PASS\n")); return err }())
	n, err := io.Copy(io.Discard, snapshot)
	testutil.FailErr(t, "read snapshot", err)
	if n != written || stream.Len() != written+5 {
		t.Fatalf("snapshot=%d written=%d total=%d", n, written, stream.Len())
	}
	testutil.FailErr(t, "close output", stream.Close())
	if account.held != 0 {
		t.Fatalf("spill reservation leaked %d", account.held)
	}
}

func TestProgramStreamHardLimitRetainsExactPrefix(t *testing.T) {
	account := &outputSpillAccount{}
	stream := newProgramStream(t.Context(), 8, account, nil)
	defer stream.Close()
	_, err := stream.Write([]byte("prefix\n"))
	testutil.FailErr(t, "write prefix", err)
	n, err := stream.Write([]byte("excess\n"))
	var limit *commandprogram.StreamLimitError
	if n != 0 || toolrejection.AsToolReject(err) == nil || toolrejection.AsToolReject(err).Code != policycode.CommandLimitExceeded || !errors.As(err, &limit) || limit.Limit != "spill_bytes" || !stream.truncated {
		t.Fatalf("overflow=(%d,%v)", n, err)
	}
	got, err := io.ReadAll(stream.snapshot(t))
	testutil.FailErr(t, "read prefix", err)
	if string(got) != "prefix\n" {
		t.Fatalf("retained prefix=%q", got)
	}
}

func TestProgramStreamMarksTruncatedWhenContextCanceledMidProgram(t *testing.T) {
	account := &outputSpillAccount{}
	ctx, cancel := context.WithCancel(t.Context())
	stream := newProgramStream(ctx, 8, account, nil)
	defer stream.Close()
	_, err := stream.Write([]byte("prefix\n"))
	testutil.FailErr(t, "write prefix", err)
	cancel()
	n, err := stream.Write([]byte("after cancel\n"))
	if n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled write=(%d,%v)", n, err)
	}
	if !stream.truncated {
		t.Fatal("canceled capture left unmarked")
	}
	got, err := io.ReadAll(stream.snapshot(t))
	testutil.FailErr(t, "read retained prefix", err)
	if string(got) != "prefix\n" {
		t.Fatalf("retained prefix=%q", got)
	}
}

func TestOutputWindowDoesNotSplitLongLinesAndNamesIncompleteCopy(t *testing.T) {
	data := strings.Repeat("x", 20000) + "\nsummary\n"
	sample, err := sampleOutput(strings.NewReader(data), 12<<10)
	testutil.FailErr(t, "sample long line", err)
	rendered, window, parts, err := sample.window(t.Context(), sedStreamAdmittedReach(t), "stdout", "output:fixture", "$output/fixture.stdout", false)
	testutil.FailErr(t, "render long line", err)
	if window.HeadEndByte != 0 || window.TailStartLine != 2 || window.OmittedLines != 1 || window.Complete || !strings.HasSuffix(rendered, "summary\n") || strings.Contains(rendered, "full output:") {
		t.Fatalf("window=%+v rendered=%q", window, rendered)
	}
	for _, part := range parts {
		if strings.Contains(string(part.data), "x") {
			t.Fatal("partial source line delivered")
		}
	}
}

func (s *programStream) snapshot(t *testing.T) io.Reader {
	t.Helper()
	reader, _, err := s.snapshotInput()
	testutil.FailErr(t, "snapshot output", err)
	return reader
}

func TestProgramStreamReservesOnlyReachedStagingCapacity(t *testing.T) {
	account := &outputSpillAccount{}
	stream := newProgramStream(t.Context(), 256<<20, account, nil)
	defer stream.Close()
	_, err := stream.Write([]byte("small output"))
	testutil.FailErr(t, "stage small output", err)
	if account.held != 1<<20 {
		t.Fatalf("reserved=%d for small output", account.held)
	}
}

func TestChildMappingsFollowInterleavedWrites(t *testing.T) {
	account := &outputSpillAccount{}
	stream := newProgramStream(t.Context(), 1024, account, testMappingMemory(t))
	defer stream.Close()
	first, second := newChildStreamView(stream), newChildStreamView(stream)
	defer first.Close()
	defer second.Close()
	for _, write := range []struct {
		view *childStreamView
		text string
	}{{first, "aa"}, {second, "bb"}, {first, "cc"}} {
		_, err := write.view.Write([]byte(write.text))
		testutil.FailErr(t, "interleaved write", err)
	}
	mapping := toolcontract.StreamSourceMapping{OutputStartByte: 0, OutputEndByte: 4, SourceStartByte: 10, SourceEndByte: 14}
	testutil.FailErr(t, "project first writer", first.RecordSourceMapping(mapping))
	got := stream.mappings.values
	if len(got) != 2 || got[0].OutputStartByte != 0 || got[0].OutputEndByte != 2 || got[1].OutputStartByte != 4 || got[1].SourceStartByte != 12 {
		t.Fatalf("interleaved mapping=%+v", got)
	}
}

func TestSessionOutputStateBoundaryReleasesForLaterPrograms(t *testing.T) {
	resources := newSessionOutputResources()
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "toolcontract.LanguageV1 failed", err)
	var maximum int64
	for _, limit := range catalog.Language.Limits {
		if limit.ID == "session_output_state_bytes" {
			maximum = limit.Maximum
			break
		}
	}
	if maximum == 0 {
		t.Fatal("missing session output state limit")
	}
	release, err := resources.ReserveProgramState(t.Context(), maximum)
	testutil.FailErr(t, "resources.ReserveProgramState failed", err)
	_, err = resources.ReserveProgramState(t.Context(), 1)
	var limit *toolcontract.ProgramMemoryLimitError
	if !errors.As(err, &limit) || limit.LimitID != "session_output_state_bytes" || limit.Maximum != maximum || limit.Observed != maximum+1 {
		t.Fatalf("one-past session state limit: %v", err)
	}
	release()
	if used := resources.InUse(); used.State != 0 {
		t.Fatalf("released session state in use: %+v", used)
	}
	fresh, err := resources.ReserveProgramState(t.Context(), 1)
	if err != nil {
		t.Fatalf("later program could not reserve: %v", err)
	}
	fresh()
}

func TestProgramStreamSessionQuotaProducesHostLimit(t *testing.T) {
	account := newSessionOutputResources()
	account.limit = 16
	stream := newProgramStream(t.Context(), 32, account, nil)
	defer stream.Close()
	_, err := stream.Write([]byte("output"))
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.CommandLimitExceeded || reject.Data["limit_id"] != "session_spill_bytes" || !stream.truncated {
		t.Fatalf("quota rejection=%v", err)
	}
}

func TestNoticeReportsExactWindowAndContinuation(t *testing.T) {
	for _, complete := range []bool{false, true} {
		sample, err := sampleOutput(strings.NewReader("one\ntwo\nthree\nfour\n"), 12)
		testutil.FailErr(t, "sample notice fixture", err)
		rendered, window, _, err := sample.window(t.Context(), sedStreamAdmittedReach(t), "stdout", "output:fixture", "$output/fixture.stdout", complete)
		testutil.FailErr(t, "render notice fixture", err)
		label := "full output:"
		if !complete {
			label = "saved output is incomplete:"
		}
		total := "4 lines (19 bytes); "
		if !complete {
			total = "saved " + total
		}
		want := "one\n... 2 lines (10 bytes) omitted from " + total + label + " $output/fixture.stdout (sed -n '2,3p' \"$output/fixture.stdout\") ...\nfour\n"
		if rendered != want || window.HeadEndLine != 1 || window.TailStartLine != 4 || window.OmittedBytes != 10 || window.Complete != complete {
			t.Fatalf("output=%q window=%+v", rendered, window)
		}
	}
}

func TestConcurrentEqualBytesRetainOnlyTheirWriterSource(t *testing.T) {
	stream := newProgramStream(t.Context(), 4096, &outputSpillAccount{}, testMappingMemory(t))
	defer stream.Close()
	var workers sync.WaitGroup
	for _, source := range []string{"disk:a/file", "disk:b/file"} {
		workers.Go(func() {
			view := newChildStreamView(stream)
			defer view.Close()
			for range 50 {
				if _, err := view.Write([]byte("xx")); err != nil {
					t.Error(err)
					return
				}
			}
			mapping := toolcontract.StreamSourceMapping{Source: toolcontract.SourcePin{SourceID: source}, OutputEndByte: 100, SourceEndByte: 100}
			if err := view.RecordSourceMapping(mapping); err != nil {
				t.Error(err)
			}
		})
	}
	workers.Wait()
	covered := make([]string, 200)
	counts := map[string]int{}
	for _, mapping := range stream.mappings.values {
		if mapping.OutputEndByte-mapping.OutputStartByte != mapping.SourceEndByte-mapping.SourceStartByte {
			t.Fatalf("changed span: %+v", mapping)
		}
		for pos := mapping.OutputStartByte; pos < mapping.OutputEndByte; pos++ {
			if covered[pos] != "" {
				t.Fatalf("byte %d attributed to both %s and %s", pos, covered[pos], mapping.Source.SourceID)
			}
			covered[pos] = mapping.Source.SourceID
			counts[mapping.Source.SourceID]++
		}
	}
	if counts["disk:a/file"] != 100 || counts["disk:b/file"] != 100 {
		t.Fatalf("source byte counts=%v", counts)
	}
}

func testMappingMemory(t *testing.T) *toolcontract.ProgramMemory {
	t.Helper()
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 32 << 20, State: 64 << 20})
	testutil.FailErr(t, "mapping memory", err)
	return memory
}

func TestInterleavedAttributionAdmissionPreservesAllOutput(t *testing.T) {
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 2048})
	testutil.FailErr(t, "bounded mapping memory", err)
	account := &outputSpillAccount{}
	stream := newProgramStream(t.Context(), 4096, account, memory)
	defer stream.Close()
	first, second := newChildStreamView(stream), newChildStreamView(stream)
	defer first.Close()
	defer second.Close()
	for i := 0; i < 100; i++ {
		for n, view := range []*childStreamView{first, second} {
			data := []byte{byte('A' + n)}
			_, err := view.Write(data)
			testutil.FailErr(t, "interleaved bytes", err)
			pin := toolcontract.SourcePin{SourceID: "disk:r1/" + strings.Repeat("path", 64) + string(data), Revision: "sha256:" + strings.Repeat("a", 64), Representation: toolcontract.UTF8SourceBytes, SHA256: strings.Repeat("a", 64), EndByte: 100}
			testutil.FailErr(t, "optional attribution", view.RecordSourceMapping(toolcontract.StreamSourceMapping{Source: pin, OutputStartByte: int64(i), OutputEndByte: int64(i + 1), SourceStartByte: int64(i), SourceEndByte: int64(i + 1)}))
		}
	}
	got, err := io.ReadAll(stream.snapshot(t))
	testutil.FailErr(t, "read complete output", err)
	snapshot, err := stream.snapshotMappings(t.Context(), int64(len(got)))
	testutil.FailErr(t, "snapshot optional mappings", err)
	defer snapshot.Close()
	if string(got) != strings.Repeat("AB", 100) || len(snapshot.Mappings) != 0 || memory.Peak().State > 2048 {
		t.Fatalf("output=%d mappings=%d memory=%+v", len(got), len(snapshot.Mappings), memory.Peak())
	}
	first.Close()
	second.Close()
	testutil.FailErr(t, "close bounded stream", stream.Close())
	if memory.InUse().State != 0 || account.held != 0 {
		t.Fatalf("attribution/storage leaked %+v disk=%d", memory.InUse(), account.held)
	}
}

func TestNestedEqualBytesUseTheirActualWriteCoordinates(t *testing.T) {
	stream := newProgramStream(t.Context(), 4096, &outputSpillAccount{}, testMappingMemory(t))
	defer stream.Close()
	outer := newChildStreamView(stream)
	defer outer.Close()
	first, second := newChildStreamView(outer), newChildStreamView(outer)
	defer first.Close()
	defer second.Close()
	for _, writer := range []io.Writer{outer, first, second} {
		_, err := writer.Write([]byte("same"))
		testutil.FailErr(t, "nested bytes", err)
	}
	for n, view := range []*childStreamView{second, first} {
		pin := toolcontract.SourcePin{SourceID: []string{"disk:r1/second", "disk:r1/first"}[n], Revision: "sha256:" + strings.Repeat("a", 64), Representation: toolcontract.UTF8SourceBytes, SHA256: strings.Repeat("a", 64), EndByte: 4}
		testutil.FailErr(t, "nested mapping", view.RecordSourceMapping(toolcontract.StreamSourceMapping{Source: pin, OutputEndByte: 4, SourceEndByte: 4}))
	}
	got := stream.mappings.values
	if len(got) != 2 || got[0].OutputStartByte != 8 || got[0].OutputEndByte != 12 || got[1].OutputStartByte != 4 || got[1].OutputEndByte != 8 {
		t.Fatalf("equal bytes acquired wrong coordinates: %+v", got)
	}
	bytes, err := io.ReadAll(stream.snapshot(t))
	testutil.FailErr(t, "nested output", err)
	if string(bytes) != "samesamesame" {
		t.Fatalf("nested bytes=%q", bytes)
	}
}

func TestChildOutputsRetainFailedStreamsWithinAdmission(t *testing.T) {
	for _, status := range []int{0, 7} {
		t.Run(string(rune('0'+status)), func(t *testing.T) {
			memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 1 << 20})
			testutil.FailErr(t, "create memory account", err)
			retained := map[string]string{}
			complete := map[string]bool{}
			run := &programRun{memory: memory, retainOutput: func(_ context.Context, execution, stream string, data []byte, full bool) error {
				if execution != "child" {
					t.Fatalf("execution = %q", execution)
				}
				retained[stream], complete[stream] = string(data), full
				return nil
			}}
			var stdout, stderr bytes.Buffer
			request := commandprogram.OperationRequest{Invocation: toolcontract.OperationInvocation{Identity: toolcontract.ExecutionIdentity{ExecutionID: "child"}}}
			streams, finish, err := run.childOutputs(t.Context(), request, commandprogram.Streams{Output: &stdout, Error: &stderr})
			testutil.FailErr(t, "admit child capture", err)
			body := strings.Repeat("x", childOutputBytes+20)
			_, err = io.WriteString(streams.Output, body)
			testutil.FailErr(t, "write stdout", err)
			_, err = io.WriteString(streams.Error, "diagnostic")
			testutil.FailErr(t, "write stderr", err)
			testutil.FailErr(t, "finish capture", finish(t.Context(), toolcontract.ProducerResult{Status: status, Terminal: toolcontract.ProducerCompleted, Complete: true}, nil))
			if stdout.String() != body || stderr.String() != "diagnostic" || memory.InUse().Working != 0 {
				t.Fatal("capture changed delivered bytes or leaked admission")
			}
			if status == 0 {
				if len(retained) != 0 {
					t.Fatal("successful stream acquired failure retention")
				}
			} else if len(retained["stdout"]) != childOutputBytes || complete["stdout"] || retained["stderr"] != "diagnostic" || !complete["stderr"] {
				t.Fatalf("retained lengths stdout=%d stderr=%d completeness=%v", len(retained["stdout"]), len(retained["stderr"]), complete)
			}
		})
	}
}

func TestChildOutputCaptureRejectsCapacityAndReturnsRetentionFailure(t *testing.T) {
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 1 << 20})
	testutil.FailErr(t, "create memory account", err)
	failed := errors.New("retention unavailable")
	run := &programRun{memory: memory, retainOutput: func(context.Context, string, string, []byte, bool) error { return failed }}
	release, err := memory.Reserve(t.Context(), 1<<20)
	testutil.FailErr(t, "occupy memory", err)
	if _, finish, err := run.childOutputs(t.Context(), commandprogram.OperationRequest{}, commandprogram.Streams{}); err == nil || finish != nil {
		t.Fatal("capture allocated beyond admission")
	}
	release()
	streams, finish, err := run.childOutputs(t.Context(), commandprogram.OperationRequest{}, commandprogram.Streams{})
	testutil.FailErr(t, "admit capture", err)
	_, err = io.WriteString(streams.Output, "observed")
	testutil.FailErr(t, "write capture", err)
	if err := finish(t.Context(), toolcontract.ProducerResult{Status: 1}, nil); !errors.Is(err, failed) || memory.InUse().Working != 0 {
		t.Fatalf("retention failure=%v memory=%+v", err, memory.InUse())
	}
}

const publishedRefA = "{{paintedwolf-secret:00000000-0000-4000-8000-000000000001}}"
const publishedRefB = "{{paintedwolf-secret:00000000-0000-4000-8000-000000000002}}"
const unpublishedRef = "{{paintedwolf-secret:00000000-0000-4000-8000-000000000003}}"

func TestCountPublishedPythonReferences(t *testing.T) {
	known := map[string]struct{}{publishedRefA: {}, publishedRefB: {}}
	chunk := bufio.NewReader(strings.NewReader("")).Size()
	for _, tc := range []struct {
		name, text string
		want       int
	}{
		{"at EOF", "end " + publishedRefA, 1},
		{"partial at EOF", publishedRefA + publishedRefB[:len(publishedRefB)-1], 1},
		{"braces before reference", strings.Repeat("{", 7) + publishedRefB, 1},
		{"crosses buffer", strings.Repeat("x", chunk-2) + publishedRefA, 1},
		{"two buffers without brace", strings.Repeat("x", 2*chunk) + publishedRefB, 1},
		{"known and unknown", publishedRefA + unpublishedRef + publishedRefB + publishedRefA, 3},
		{"unknown only", unpublishedRef, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := countPublishedReferences(strings.NewReader(tc.text), known)
			testutil.FailErr(t, "count published references", err)
			if got != tc.want {
				t.Fatalf("count = %d, want %d", got, tc.want)
			}
		})
	}
	for _, prefix := range []string{"ordinary", "{partial"} {
		failure := errors.New("interrupted read")
		_, err := countPublishedReferences(io.MultiReader(strings.NewReader(prefix), iotest.ErrReader(failure)), known)
		if !errors.Is(err, failure) {
			t.Fatal("stream read error was lost")
		}
	}
}

func TestCollectPublishedPythonStreams(t *testing.T) {
	ctx := t.Context()
	run := &programRun{}
	testutil.FailErr(t, "no output collector", collectPublishedPythonStreams(ctx, run, nil))
	run.root.Identity.ProgramID = "program"
	run.tc.Effects.Out = &tools.ToolInvocationOut{}
	facts := &run.tc.Effects.Out.Facts
	for _, pair := range []struct{ id, ref string }{{"first", publishedRefA}, {"second", publishedRefB}} {
		*facts = facts.WithPythonReferencePlaces(guidance.PythonReferencePlaces{ExecutionID: pair.id, StreamReferences: map[string]struct{}{pair.ref: {}}})
	}
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "load program memory limits", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "create stream budget", err)
	var outputs screenedProgramOutputs
	for _, stream := range []struct{ name, body string }{{"stderr", unpublishedRef}, {"stdout", publishedRefA + publishedRefB}} {
		spill, err := tooloutput.RetainScreenedStream(ctx, tooloutput.ScreenedReader(io.NopCloser(strings.NewReader(stream.body))), tooloutput.StreamSpillOptions{
			Store: blobstore.Store{Root: t.TempDir()}, ClaimID: stream.name, MaximumBytes: 1024, Admission: &outputSpillAccount{}, WorkingMemory: memory, RetainedState: memory,
		})
		testutil.FailErr(t, "retain test stream", err)
		t.Cleanup(func() { testutil.FailErr(t, "close test spill", spill.Close()) })
		outputs = append(outputs, screenedProgramOutput{name: stream.name, spill: spill})
	}
	testutil.FailErr(t, "collect unknown-only stream", collectPublishedPythonStreams(ctx, run, outputs[:1]))
	if len(facts.PythonUnresolvedPlaces) != 2 {
		t.Fatal("unknown reference created a published observation")
	}
	testutil.FailErr(t, "collect final streams", collectPublishedPythonStreams(ctx, run, outputs))
	want := []pythonruntime.ReferencePlace{{Kind: "stdout", Count: 2}}
	if len(facts.PythonUnresolvedPlaces) != 3 || facts.PythonUnresolvedPlaces[2].ExecutionID != "program" || !reflect.DeepEqual(facts.PythonUnresolvedPlaces[2].Places, want) {
		t.Fatal("published observation lost the program identity, final stream name or reference count")
	}
	bad := screenedProgramOutputs{{name: "stdout", spill: &tooloutput.StreamSpill{}}}
	if collectPublishedPythonStreams(ctx, run, bad) == nil {
		t.Fatal("unreadable spill was accepted")
	}
}
