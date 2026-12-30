package toolhost

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestPipeSemanticsIncrementalNativeConsumers(t *testing.T) {
	for _, tc := range []struct{ name, program, output string }{
		{"xargs", "yes hello | xargs -n1 echo | head -1", "hello\n"},
		{"parallel xargs", "yes hello | xargs -P2 -n1 echo | head -1", "hello\n"},
		{"tee", "yes hello | tee | head -1", "hello\n"},
		{"yq", `yes '{"value":1}' | yq -p json -o json -I0 . | head -1`, "{\"value\":1}\n"},
		{"sed", "yes hello | sed -n '1p;1q'", "hello\n"},
		{"awk", "yes hello | awk '{ print; exit }'", "hello\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newPipeSemanticsEnv(t)
			out, err := env.Call(t, t.Context(), tc.program)
			testutil.FailErr(t, "run incremental "+tc.name, err)
			result := decodePipeOutcome(t, out)
			if result.Status != 0 || result.State != "completed" || result.Stdout != tc.output {
				t.Fatalf("%s: status=%d state=%s stdout=%q stderr=%q", tc.name, result.Status, result.State, result.Stdout, result.Stderr)
			}
		})
	}
}

func TestPipeSemanticsSpilledSortIntoEarlyConsumer(t *testing.T) {
	env := newPipeSemanticsEnv(t)
	// Per-record bookkeeping alone exceeds the catalog's 8 MiB sort buffer.
	out, err := env.Call(t, t.Context(), "seq 200000 -1 1 | sort -n | head -3")
	testutil.FailErr(t, "spilled sort into head", err)
	result := decodePipeOutcome(t, out)
	if result.Status != 0 || result.State != "completed" || result.Stdout != "1\n2\n3\n" {
		t.Fatalf("spilled sort result=%+v", result)
	}
}

func TestPipeSemanticsPrintfPaddingIntoEarlyConsumer(t *testing.T) {
	env := newPipeSemanticsEnv(t)
	for _, item := range []struct{ format, want string }{{"%100000000s", " "}, {"%100000000d", " "}, {"%0100000000d", "0"}, {"%#0100000000x", "0"}, {"%100000000.2f", " "}} {
		out, err := env.Call(t, t.Context(), "printf '"+item.format+"' 1 | head -c1")
		testutil.FailErr(t, "streamed printf padding", err)
		outcome := decodePipeOutcome(t, out)
		if outcome.Status != 0 || outcome.Stdout != item.want {
			t.Fatalf("padding %s: %+v", item.format, outcome)
		}
	}
}

// The producer withholds the gzip trailer until the reader has seen the first
// decoded line, so the program finishes only if zcat emits before upstream
// EOF. The reader then drains the stream, so every child ends on its own.
func TestPipeSemanticsGzipBeforeUpstreamEOF(t *testing.T) {
	env := newPipeSemanticsEnv(t)
	payload := make([]byte, 128<<10)
	_, err := rand.New(rand.NewSource(1)).Read(payload)
	testutil.FailErr(t, "seed deterministic payload", err)
	copy(payload, "ready\n")
	var encoded bytes.Buffer
	writer := gzip.NewWriter(&encoded)
	_, err = writer.Write(payload)
	testutil.FailErr(t, "compress payload", err)
	testutil.FailErr(t, "flush gzip prefix", writer.Flush())
	prefix := encoded.Len()
	testutil.FailErr(t, "close gzip", writer.Close())
	testutil.FailErr(t, "write prefix", os.WriteFile(filepath.Join(env.Dir, "prefix.gz"), encoded.Bytes()[:prefix], 0o600))
	testutil.FailErr(t, "write suffix", os.WriteFile(filepath.Join(env.Dir, "suffix.gz"), encoded.Bytes()[prefix:], 0o600))
	out, err := env.Call(t, t.Context(), `external -- /bin/sh -c 'cat prefix.gz; while [ ! -f downstream.ready ]; do sleep .01; done; cat suffix.gz' | zcat | external -- /bin/sh -c 'IFS= read -r line; : > downstream.ready; cat > rest.bin; printf "%s\n" "$line"'`)
	testutil.FailErr(t, "gzip before upstream EOF", err)
	result := decodePipeOutcome(t, out)
	if result.Status != 0 || result.State != "completed" || result.Stdout != "ready\n" {
		t.Fatalf("gzip progress: %+v", result)
	}
	rest, err := os.ReadFile(filepath.Join(env.Dir, "rest.bin"))
	testutil.FailErr(t, "read drained remainder", err)
	if !bytes.Equal(rest, payload[len("ready\n"):]) {
		t.Fatalf("drained %d bytes, want the %d bytes after the first line", len(rest), len(payload)-len("ready\n"))
	}
}

func TestParallelXargsMergedLines(t *testing.T) {
	env := newPipeSemanticsEnv(t)
	raw, err := env.Call(t, t.Context(), "seq 1 24 | xargs -t -P4 -n1 echo 2>&1")
	testutil.FailErr(t, "merge parallel trace and output", err)
	got := decodePipeOutcome(t, raw)
	var want strings.Builder
	for i := 1; i <= 24; i++ {
		fmt.Fprintf(&want, "%d\necho %d\n", i, i)
	}
	if got.Status != 0 || got.Stdout != want.String() || got.Stderr != "" {
		t.Fatalf("parallel output=%q stderr=%q status=%d", got.Stdout, got.Stderr, got.Status)
	}
}

// countedInput counts the reads that returned bytes. A pipe hands its reader
// one producer write at a time, so the count bounds the producer's writes.
type countedInput struct {
	io.Reader
	deliveries *int
}

func (c countedInput) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	if n > 0 {
		*c.deliveries++
	}
	return n, err
}

// countPipeDeliveries counts what the named consumer reads from its pipe.
func countPipeDeliveries(t *testing.T, env *pipeSemanticsEnv, consumer string) *int {
	t.Helper()
	deliveries := new(int)
	owners := env.Runtime.Owners
	env.Runtime.Owners = func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, memory *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		bound, err := owners(tc, paths, memory, admission)
		if err != nil {
			return bound, err
		}
		native := bound.Natives[consumer]
		if native.Prepare == nil {
			t.Fatalf("%s has no native owner to observe", consumer)
		}
		prepare := native.Prepare
		native.Prepare = func(ctx context.Context, paths *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
			prepared, err := prepare(ctx, paths, dispatch, request)
			if err != nil {
				return prepared, err
			}
			invoke := prepared.Invoke
			prepared.Invoke = func(ctx context.Context, admitted tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
				streams.Input = countedInput{Reader: streams.Input, deliveries: deliveries}
				return invoke(ctx, admitted, streams)
			}
			return prepared, nil
		}
		bound.Natives[consumer] = native
		return bound, nil
	}
	return deliveries
}

// A pipe keeps no source mappings, so search batches its records for one:
// the consumer sees far fewer deliveries than records.
func TestSearchBatchesRecordsIntoAPipe(t *testing.T) {
	const records = 20_000
	env := newPipeSemanticsEnv(t)
	var lines strings.Builder
	for i := range records {
		fmt.Fprintf(&lines, "needle %05d\n", i)
	}
	testutil.FailErr(t, "write lines", os.WriteFile(filepath.Join(env.Dir, "lines.txt"), []byte(lines.String()), 0o600))
	tree := filepath.Join(env.Dir, "tree")
	testutil.FailErr(t, "create tree", os.Mkdir(tree, 0o700))
	for i := range records {
		testutil.FailErr(t, "create entry", os.WriteFile(filepath.Join(tree, fmt.Sprintf("f%05d", i)), nil, 0o600))
	}
	deliveries := countPipeDeliveries(t, env, "wc")
	for _, program := range []string{"grep needle lines.txt | wc -l", "find tree -type f | wc -l"} {
		t.Run(program, func(t *testing.T) {
			*deliveries = 0
			out, err := env.Call(t, t.Context(), program)
			testutil.FailErr(t, "run "+program, err)
			result := decodePipeOutcome(t, out)
			if result.Status != 0 || strings.TrimSpace(result.Stdout) != fmt.Sprint(records) {
				t.Fatalf("%s: %+v", program, result)
			}
			if *deliveries == 0 || *deliveries > records/100 {
				t.Fatalf("%s: %d records reached the pipe in %d deliveries", program, records, *deliveries)
			}
		})
	}
}
