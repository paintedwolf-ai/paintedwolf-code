package native_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

type savedCheckReply struct {
	State    string                      `json:"state"`
	ExitCode *int                        `json:"exit_code"`
	Verdict  string                      `json:"verdict"`
	Saved    *scratchexport.SavedSummary `json:"saved"`
	Error    *struct {
		Code               string `json:"code"`
		OperationCompleted bool   `json:"operation_completed"`
	} `json:"export_error"`
}

// The reply to a check whose result goes to a file says how the check ended,
// whether the call, its detached program, or a restart settles it. A check that
// was stopped has no result, so it says that and leaves no file.
func TestSavedCheckReplySaysHowTheCheckEnded(t *testing.T) {
	// The check cannot end before the test lets it, so a detached one has parked.
	const gated = "while [ ! -f go ]; do sleep 0.02; done; "
	for _, tc := range []struct {
		name, end, state, verdict string
		exit                      int
	}{
		{name: "passed", end: "true", state: "completed", verdict: "passed"},
		{name: "failed", end: "exit 3", state: "completed", verdict: "failed", exit: 3},
		{name: "stopped", state: "interrupted"},
	} {
		for _, path := range []string{"call", "detached", "restart"} {
			if path == "call" && tc.end == "" {
				continue
			}
			t.Run(tc.name+" "+path, func(t *testing.T) {
				f := programtest.New(t, programtest.Options{})
				scratchDir, metaDir := t.TempDir(), t.TempDir()
				svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), fixedMetaOutcomes(t.TempDir()))
				allow := func(context.Context, scratch.Destination) error { return nil }
				f.Runtime.PendingVerify = scratchexport.PendingVerifyCoordinator{
					Service: svc, OriginLookup: invocation.NewReceiptOriginReader(f.Database),
					SessionDirs:    func(context.Context, string) (string, string, bool, error) { return scratchDir, metaDir, true, nil },
					AuthorizeWrite: func(context.Context, string, scratch.Destination) error { return nil },
				}
				parking := &testVerifyParking{}
				args := map[string]any{"command": tc.end, "save_as": "check.json"}
				if path != "call" {
					f.Runtime.Parking, f.Runtime.ParkThreshold = parking, time.Millisecond
					args["command"], args["until_complete"] = gated+tc.end, true
				}
				if path == "restart" {
					delete(args, "save_as")
				}
				var invocationID string
				verify := &native.VerifyTool{Programs: f.Runtime}
				reply, err := f.Invoke(t, t.Context(), "verify", args, func(ctx context.Context, args map[string]any, call tools.ToolContext) (string, error) {
					invocationID = call.Invocation.ID
					call.Host.SessionScratchDir, call.Host.SessionScratchExportMetaDir = scratchDir, metaDir
					call.Host.ScratchExport, call.Host.AuthorizeScratchWrite = svc, allow
					call.Host.MaxToolSpillBytes = 1 << 20
					return tools.WithSaveAs("verify", verify.Run)(ctx, args, call)
				})
				testutil.FailErr(t, "run the check", err)
				if path != "call" {
					var parked command.ParkedProgramResult
					testutil.FailErr(t, "decode the parked reply", json.Unmarshal([]byte(reply), &parked))
					if tc.end == "" {
						f.Runtime.Supervisor.Interrupt(parked.ProgramID)
					} else {
						testutil.FailErr(t, "let the check end", os.WriteFile(filepath.Join(f.Dir, "go"), nil, 0o600))
					}
					reply = testutil.Receive(t, "the check settles", parking.lastLease().settled)
					if path == "restart" {
						testutil.FailErr(t, "bind the export", f.Runtime.PendingVerify.PersistPending(t.Context(), scratchexport.PersistPendingRequest{
							SessionID: f.Session, InvocationID: invocationID, ProgramID: parked.ProgramID,
							DestRel: "check.json", ScratchDir: scratchDir, MetaDir: metaDir, SpillCeiling: 1 << 20,
						}))
						reply, err = f.Runtime.ReceiptResult(t.Context(), f.Session, parked.ProgramID)
						testutil.FailErr(t, "settle from the receipt", err)
					}
				}
				var got savedCheckReply
				testutil.FailErr(t, "decode the reply", json.Unmarshal([]byte(reply), &got))
				if got.State != tc.state {
					t.Fatalf("the reply does not say how the check ended: %s", reply)
				}
				_, statErr := os.Stat(filepath.Join(scratchDir, "check.json"))
				if tc.end == "" {
					if got.Saved != nil || got.Error == nil || got.Error.OperationCompleted || !errors.Is(statErr, fs.ErrNotExist) ||
						got.Error.Code != scratchexport.ErrorCode(scratchexport.ErrOperationUnfinished).String() {
						t.Fatalf("a stopped check: file=%v reply=%s", statErr, reply)
					}
					return
				}
				verdict := tc.verdict
				if path == "restart" {
					verdict = ""
				}
				if got.Saved == nil || statErr != nil || got.ExitCode == nil || *got.ExitCode != tc.exit || got.Verdict != verdict {
					t.Fatalf("file=%v reply=%s", statErr, reply)
				}
			})
		}
	}
}

// However a check ends, its reply is a short view and its last line names the
// file that holds the whole output.
func TestEveryWayACheckEndsNamesItsWholeOutput(t *testing.T) {
	const whole = 200_000
	for _, path := range []string{"call", "detached", "restart"} {
		t.Run(path, func(t *testing.T) {
			f := programtest.New(t, programtest.Options{})
			parking := &testVerifyParking{}
			args := map[string]any{"command": fmt.Sprintf("head -c %d /dev/zero | tr '\\0' x; exit 3", whole)}
			if path != "call" {
				f.Runtime.Parking, f.Runtime.ParkThreshold = parking, time.Millisecond
				args["command"], args["until_complete"] = "while [ ! -f go ]; do sleep 0.02; done; "+args["command"].(string), true
			}
			f.Configure = func(call *tools.ToolContext) { call.Effects.Out = &tools.ToolInvocationOut{} }
			verify := &native.VerifyTool{Programs: f.Runtime}
			reply, err := f.Invoke(t, t.Context(), "verify", args, verify.Run)
			testutil.FailErr(t, "run the check", err)
			if path != "call" {
				var parked command.ParkedProgramResult
				testutil.FailErr(t, "decode the parked reply", json.NewDecoder(strings.NewReader(reply)).Decode(&parked))
				testutil.FailErr(t, "let the check end", os.WriteFile(filepath.Join(f.Dir, "go"), nil, 0o600))
				reply = testutil.Receive(t, "the check settles", parking.lastLease().settled)
				if path == "restart" {
					reply, err = f.Runtime.ReceiptResult(t.Context(), f.Session, parked.ProgramID)
					testutil.FailErr(t, "read the receipt", err)
				}
			}
			var got command.ProgramOutcome
			testutil.FailErr(t, "decode the reply", json.NewDecoder(strings.NewReader(reply)).Decode(&got))
			lines := strings.Split(strings.TrimSpace(reply), "\n")
			name, named := strings.CutPrefix(lines[len(lines)-1], "output_path: @output/")
			if got.Status != 3 || !named || len(reply) > tools.KeptReplyBytes+200 {
				t.Fatalf("status %d, reply of %d bytes ends with %q", got.Status, len(reply), lines[len(lines)-1])
			}
			file, err := os.Stat(filepath.Join(f.OutputDir, name))
			testutil.FailErr(t, "find the named file", err)
			if file.Size() != whole {
				t.Fatalf("the file has %d bytes, want %d", file.Size(), whole)
			}
		})
	}
}
