package invocation_test

import (
	"bytes"
	"context"
	"io"
	"testing"

	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	wire "github.com/lycaon/lycaon/pkg/api"
	"reflect"
	"strings"
)

type outputQuota struct{ disk, state, memory int }

func (q *outputQuota) ReserveKept(context.Context, tooloutput.KeptPart, int64) (func(), error) {
	q.disk++
	return func() { q.disk-- }, nil
}
func (q *outputQuota) ReserveFreeKept(ctx context.Context, part tooloutput.KeptPart, n int64) (func(), error) {
	return q.ReserveKept(ctx, part, n)
}
func (q *outputQuota) NewKeptHold() tooloutput.KeptHold {
	return testutil.NewKeptHold(q.ReserveKept, q.ReserveFreeKept)
}
func (q *outputQuota) ReserveProgramState(context.Context, int64) (func(), error) {
	q.state++
	return func() { q.state-- }, nil
}
func (q *outputQuota) Reserve(context.Context, int64) (func(), error) {
	q.memory++
	return func() { q.memory-- }, nil
}

func TestProgramSourceIsStoredWithItsProgram(t *testing.T) {
	f := newProgramReceiptFixture(t)
	_, err := f.database.ExecContext(t.Context(), `DELETE FROM invocation_programs WHERE id=?`, f.program)
	testutil.FailErr(t, "prepare fresh parent", err)
	root := t.TempDir()
	store := f.recorder.ProgramBlobStore(t.Context(), blobstore.Store{Root: root, Dir: tooloutput.ToolOutputSpillDir})
	quota := &outputQuota{}
	spill, err := tooloutput.RetainScreenedStream(t.Context(), tooloutput.ScreenedReader(io.NopCloser(bytes.NewBufferString("${op} arg"))), tooloutput.StreamSpillOptions{Store: store, ClaimID: f.program, MaximumBytes: 64, PreviewBytes: 3, Admission: quota, WorkingMemory: quota, RetainedState: quota})
	testutil.FailErr(t, "store submitted source", err)
	defer spill.Close()

	_, err = f.database.ExecContext(t.Context(), `CREATE TRIGGER fixture_program_fault BEFORE INSERT ON invocation_programs BEGIN SELECT RAISE(ABORT,'fixture ledger fault'); END`)
	testutil.FailErr(t, "install program ledger fault", err)
	if err := f.recorder.BeginProgramWithSource(t.Context(), f.sourceStart, spill, false); err == nil {
		t.Fatal("ledger failure recorded a program")
	}
	_, err = f.database.ExecContext(t.Context(), `DROP TRIGGER fixture_program_fault`)
	testutil.FailErr(t, "remove program ledger fault", err)
	testutil.FailErr(t, "record source and program", f.recorder.BeginProgramWithSource(t.Context(), f.sourceStart, spill, false))
	testutil.FailErr(t, "close recorded source", spill.Close())
	if *quota != (outputQuota{}) {
		t.Fatalf("recorded source is still reserved: %+v", quota)
	}
	var children int
	testutil.FailErr(t, "count executions", f.database.QueryRowContext(t.Context(), `SELECT count(*) FROM invocation_program_executions WHERE program_id=?`, f.program).Scan(&children))
	if children != 0 {
		t.Fatal("storing a source created an execution")
	}

	// Another host reads the source from its row alone.
	outputs, err := invocation.NewProgramOutputRetention(t.Context(), invocation.NewSQLRecorder(f.database), blobstore.Store{Root: root}, f.session, "", quota)
	testutil.FailErr(t, "open outputs again", err)
	if got := readOutput(t, outputs, f.session, f.program, f.sourceStart.Version.SourceReference); got != "${op} arg" {
		t.Fatalf("source = %q", got)
	}
	if *quota != (outputQuota{}) {
		t.Fatalf("reading leaked: %+v", quota)
	}
}

func readOutput(t *testing.T, outputs *invocation.ProgramOutputRetention, session, program, reference string) string {
	t.Helper()
	read, err := outputs.Open(t.Context(), session, program, reference)
	testutil.FailErr(t, "open "+reference, err)
	body, err := io.ReadAll(read.Reader)
	testutil.FailErr(t, "read "+reference, errors.Join(err, read.Reader.Close()))
	return string(body)
}

func TestIncompleteDeliveryWindowSurvivesReopenWithoutChangingExecution(t *testing.T) {
	f := newProgramReceiptFixture(t)
	before, err := f.recorder.ReadProgramPage(t.Context(), f.session, f.program, "", 10)
	testutil.FailErr(t, "read execution before delivery", err)
	quota := &outputQuota{}
	store := f.recorder.ProgramBlobStore(t.Context(), blobstore.Store{Root: t.TempDir()})
	lifetime, err := invocation.NewProgramOutputRetention(t.Context(), f.recorder, store, f.session, "", quota)
	testutil.FailErr(t, "open output lifetime", err)
	input, output := io.Pipe()
	failure := &toolcontract.ProgramMemoryLimitError{LimitID: "session_spill_bytes", Maximum: 1048576, Observed: 1048577}
	go func() { _, _ = output.Write([]byte("prefix\n")); _ = output.CloseWithError(failure) }()
	spill, err := tooloutput.RetainScreenedStream(t.Context(), tooloutput.ScreenedReader(input), tooloutput.StreamSpillOptions{Store: store, ClaimID: f.program + ":stdout", MaximumBytes: 64, Admission: quota, WorkingMemory: quota, RetainedState: quota})
	testutil.FailErr(t, "retain incomplete output", err)
	defer spill.Close()
	ref := "output:program:" + f.program + ":stdout"
	_, err = lifetime.Attach(t.Context(), f.program, invocation.RetainedOutput{Stream: "stdout", Reference: ref, Complete: false}, spill)
	testutil.FailErr(t, "attach incomplete output", err)
	window := wire.CommandProgramOutputWindow{Stream: "stdout", Ref: ref, OutputPath: "@output/" + f.program + ".stdout", TotalBytes: 7, TotalLines: 1, Complete: false, InlineBudgetBytes: 12 << 10, Limit: &wire.CommandProgramOutputLimit{Code: "COMMAND_LIMIT_EXCEEDED", LimitID: failure.LimitID, Maximum: failure.Maximum, Observed: failure.Observed}}
	testutil.FailErr(t, "attach partial delivery facts", lifetime.AttachDeliveryWindow(t.Context(), f.program, window))
	reopened := invocation.NewSQLRecorder(f.database)
	after, err := reopened.ReadProgramPage(t.Context(), f.session, f.program, "", 10)
	testutil.FailErr(t, "read partial delivery after reopen", err)
	if len(after.Program.Outputs) != 1 || !reflect.DeepEqual(after.Program.Outputs[0], window) || after.Program.State != before.Program.State || after.Program.StopCode != before.Program.StopCode || !reflect.DeepEqual(after.Program.StatusCode, before.Program.StatusCode) {
		t.Fatalf("delivery changed execution: before=%+v after=%+v", before.Program, after.Program)
	}
}

// Output bytes are required; optional source attribution may exceed receipt
// bounds without changing either the retained body or the delivery decision.
func TestProgramOutputOmitsUnadmittedMappingsAndKeepsCompleteBody(t *testing.T) {
	for _, mode := range []string{"encoding", "memory", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			f := newProgramReceiptFixture(t)
			quota := &mappingQuota{maximum: 1 << 30}
			store := f.recorder.ProgramBlobStore(t.Context(), blobstore.Store{Root: t.TempDir(), Dir: tooloutput.ToolOutputSpillDir})
			lifetime, err := invocation.NewProgramOutputRetention(t.Context(), f.recorder, store, f.session, "", quota)
			testutil.FailErr(t, "create lifetime", err)
			body := strings.Repeat("x", 400)
			spill, err := tooloutput.RetainScreenedStream(t.Context(), tooloutput.ScreenedReader(io.NopCloser(strings.NewReader(body))), tooloutput.StreamSpillOptions{Store: store, ClaimID: f.program + ":stdout", MaximumBytes: 1024, Admission: quota, WorkingMemory: quota, RetainedState: quota})
			testutil.FailErr(t, "retain complete body", err)
			defer spill.Close()
			mappings := make([]toolcontract.StreamSourceMapping, len(body))
			for i := range mappings {
				source := fmt.Sprintf("source:%d", i)
				if mode == "encoding" && i == 0 {
					source += strings.Repeat("s", 90<<20)
				}
				mappings[i] = toolcontract.StreamSourceMapping{Source: toolcontract.SourcePin{SourceID: source, Revision: "r1", SHA256: strings.Repeat("a", 64), StartByte: 0, EndByte: 1}, OutputStartByte: int64(i), OutputEndByte: int64(i + 1), SourceStartByte: 0, SourceEndByte: 1}
			}
			if mode == "memory" {
				quota.maximum = 4096
			}
			if mode == "invalid" {
				mappings[len(mappings)-1].SourceEndByte = 2
			}
			ref := "output:program:" + f.program + ":stdout"
			admitted, err := lifetime.Attach(t.Context(), f.program, invocation.RetainedOutput{Stream: "stdout", Reference: ref, Complete: true, Mappings: mappings}, spill)
			if mode == "invalid" {
				if err == nil {
					t.Fatal("invalid exact mapping accepted")
				}
			} else {
				testutil.FailErr(t, "attach body without optional maps", err)
				if len(admitted) != 0 {
					t.Fatal("unadmitted mapping returned for immediate source credit")
				}
				reopened := invocation.NewSQLRecorder(f.database)
				quota.maximum = 1
				_, err = reopened.ReadProgramOutputMappings(t.Context(), f.session, f.program, ref, quota)
				var limit *toolcontract.ProgramMemoryLimitError
				if !errors.As(err, &limit) || quota.memory != 0 {
					t.Fatalf("decode preceded admission or leaked: %v %+v", err, quota)
				}
				quota.maximum = 1 << 30
				read, err := reopened.ReadProgramOutputMappings(t.Context(), f.session, f.program, ref, quota)
				testutil.FailErr(t, "read actual persisted mapping decision", err)
				if read.Blob.Size != int64(len(body)) || len(read.Mappings) != 0 {
					t.Fatalf("changed body or persisted rejected credit: %+v %d", read.Blob, len(read.Mappings))
				}
				if quota.memory != 1 {
					t.Fatal("mapping decode lease ended before consumer")
				}
				read.Close()
				read.Close()
				quota.maximum = 1 << 30
				reader, err := lifetime.Open(t.Context(), f.session, f.program, ref)
				testutil.FailErr(t, "reopen complete retained body", err)
				actual, err := io.ReadAll(reader.Reader)
				testutil.FailErr(t, "read retained body", err)
				testutil.FailErr(t, "close retained body", reader.Reader.Close())
				if string(actual) != body {
					t.Fatal("optional attribution changed bytes")
				}
			}
			testutil.FailErr(t, "close output", spill.Close())
			if quota.disk != 0 || quota.state != 0 || quota.memory != 0 {
				t.Fatalf("leaked admission: %+v", quota)
			}
		})
	}
}

type mappingQuota struct {
	outputQuota
	maximum int64
}

func (q *mappingQuota) Reserve(ctx context.Context, amount int64) (func(), error) {
	if amount > q.maximum {
		return nil, &toolcontract.ProgramMemoryLimitError{LimitID: "evaluation_memory_bytes", Maximum: q.maximum, Observed: amount}
	}
	return q.outputQuota.Reserve(ctx, amount)
}
