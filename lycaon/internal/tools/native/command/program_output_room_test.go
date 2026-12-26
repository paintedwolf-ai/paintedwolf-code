package command_test

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

const roomLimit = int64(16 << 20)

// A chat that prints several times what it may keep still runs its next command
// and stores all of its output, also after the engine restarted. It never keeps
// more than that, and says so when it is asked for what made room.
func TestCommandOutputNeverBlocksTheNextCommand(t *testing.T) {
	f := programtest.New(t, programtest.Options{
		Tools: []string{"wc"},
		Owners: func(programtest.OwnerPorts) func(tools.ToolContext, *projectpaths.ProgramPaths, *toolcontract.ProgramMemory, tooloutput.SpillAdmission) (command.ProgramOwners, error) {
			return func(tools.ToolContext, *projectpaths.ProgramPaths, *toolcontract.ProgramMemory, tooloutput.SpillAdmission) (command.ProgramOwners, error) {
				return command.ProgramOwners{Natives: map[string]command.NativeOperation{
					"wc": {Tool: "wc", Prepare: func(_ context.Context, frame *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
						operand := request.Argv[len(request.Argv)-1].Value
						return command.NativePrepared{Invoke: func(ctx context.Context, _ tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
							bound, err := frame.Bind(ctx, operand, false)
							if err != nil {
								return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerRefused, EffectCertainty: toolcontract.EffectNone}, err
							}
							file, err := bound.Open()
							if err != nil {
								return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, err
							}
							defer file.Close()
							n, err := io.Copy(io.Discard, file)
							if err != nil {
								return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, err
							}
							_, _ = fmt.Fprintf(streams.Output, "%d %s\n", n, operand)
							return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, nil
						}}, nil
					}},
				}}, nil
			}
		},
	})
	command.LimitSessionSpill(f.Runtime, f.Session, roomLimit)
	printed := int64(0)
	var paths []string
	for i := range 40 {
		if i == 20 {
			restartRuntime(f)
			command.LimitSessionSpill(f.Runtime, f.Session, roomLimit)
		}
		beginModelStep(t, f, i+1)
		// Every run prints different text, so no stored body is shared.
		out, err := f.Call(t, t.Context(), fmt.Sprintf("external -- /usr/bin/seq %d %d", 1000000+i, 1200000+i))
		if err != nil {
			t.Fatalf("command %d after %d printed bytes: %v", i, printed, err)
		}
		result := decodeOutcome(t, out)
		if result.State != "completed" || result.Refusal != nil || result.OutputLimit != nil || len(result.Outputs) != 1 || !result.Outputs[0].Complete {
			t.Fatalf("command %d after %d printed bytes: state=%s refusal=%+v limit=%+v outputs=%+v", i, printed, result.State, result.Refusal, result.OutputLimit, result.Outputs)
		}
		printed += result.Outputs[0].TotalBytes
		paths = append(paths, result.Outputs[0].OutputPath)
		if held := treeBytes(t, f.Runtime.Blobs.Root) + treeBytes(t, f.OutputDir); held > roomLimit {
			t.Errorf("command %d leaves %d bytes on disk, limit %d", i, held, roomLimit)
		}
	}
	if printed < 3*roomLimit {
		t.Fatalf("printed only %d bytes", printed)
	}

	_, err := f.Call(t, t.Context(), fmt.Sprintf("wc -c %q", paths[len(paths)-2]))
	testutil.FailErr(t, "read the output of the step before", err)
	out, err := f.Call(t, t.Context(), fmt.Sprintf("wc -c %q", paths[0]))
	var code string
	var details map[string]any
	if reject := toolrejection.AsToolReject(err); reject != nil {
		code, details = reject.Code.String(), reject.Data
	} else if refusal := decodeOutcome(t, out).Refusal; refusal != nil {
		code, details = refusal.Code, refusal.Details
	}
	if code != policycode.SessionOutputUnavailable.String() || details["output_released"] != true {
		t.Fatalf("read of released output: err=%v code=%q details=%+v", err, code, details)
	}
}

func beginModelStep(t *testing.T, f *programtest.Fixture, ord int) {
	t.Helper()
	entry, now := fmt.Sprintf("step-%d", ord), timelayout.Format(time.Now().UTC())
	_, err := f.Database.ExecContext(t.Context(), `INSERT INTO session_entries (id, session_id, ord, created_at) VALUES (?, ?, ?, ?)`, entry, f.Session, ord, now)
	testutil.FailErr(t, "insert step entry", err)
	_, err = f.Database.ExecContext(t.Context(), `INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority, trust_tier, seq, ord, ts, tool_calls_json)
		VALUES (?, ?, ?, 'assistant', '', 'model', 'none', 'untrusted', ?, ?, ?, '[{}]')`, entry, entry, f.Session, ord, ord, now)
	testutil.FailErr(t, "insert step message", err)
}

func restartRuntime(f *programtest.Fixture) {
	before := f.Runtime
	f.Runtime = &command.ProgramRuntime{
		Executor: before.Executor, Registry: before.Registry, Recorder: before.Recorder, Blobs: before.Blobs, Projector: before.Projector,
		Boundary: before.Boundary, Progress: before.Progress, Supervisor: before.Supervisor, Evaluate: before.Evaluate, Sessions: before.Sessions,
		Ports: before.Ports, Provenance: before.Provenance, SourceObserver: before.SourceObserver, Owners: before.Owners,
	}
}

func treeBytes(t *testing.T, root string) int64 {
	t.Helper()
	var total int64
	testutil.FailErr(t, "measure kept output", filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		info, err := entry.Info()
		if err == nil {
			total += info.Size()
		}
		return err
	}))
	return total
}
