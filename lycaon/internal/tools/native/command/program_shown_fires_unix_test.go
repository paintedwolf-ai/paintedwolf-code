//go:build unix

package command_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/watchcommand"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

// firedPort has a fire for every query at once.
type firedPort struct {
	watchcommand.Port
	out  *tools.ToolInvocationOut
	fire tools.ShownFire
}

func (*firedPort) HasRecordsDB(context.Context) bool { return true }

func (p *firedPort) WaitQuery(context.Context, queryengine.ParsedBuiltin, *commandprogram.ExecutionWait, time.Duration, watchcommand.Unknown) (watchcommand.WaitResult, *sqlshape.Refusal, error) {
	p.out.AddShownFire(p.fire)
	return watchcommand.WaitResult{Output: "fired\n"}, nil, nil
}

// A fire that a program printed before it left its call closes with the message
// that shows the program's output: its own result, or the end of the job that it
// goes on as.
func TestAFireOfAProgramThatLeavesItsCallGoesWithItsOutput(t *testing.T) {
	for _, parks := range []bool{true, false} {
		t.Run(map[bool]string{true: "it parks", false: "it goes on as a job"}[parks], func(t *testing.T) {
			f := newProgramFixture(t)
			clock, parking := programtest.NewManualClock(), newRecordingParking()
			parking.unavailable = !parks
			f.Runtime.Clock, f.Runtime.Parking = clock, parking
			left, released := make(chan string, 1), make(chan struct{}, 1)
			f.Runtime.WatchBuiltins = func(tc tools.ToolContext) watchcommand.Port {
				return &firedPort{out: tc.Effects.Out, fire: tools.ShownFire{ID: "fire",
					Release:      func() { released <- struct{}{} },
					LeaveWithJob: func(_ context.Context, handle string) error { left <- handle; return nil },
				}}
			}
			var call *tools.ToolInvocationOut
			f.Configure = func(tc *tools.ToolContext) {
				call = &tools.ToolInvocationOut{}
				tc.Effects.Out = call
			}
			_, err := f.call(t, t.Context(), "external -- /bin/sh -c 'until test -e go; do sleep 0.02; done' &")
			testutil.FailErr(t, "launch & job", err)
			done := make(chan callResult, 1)
			go func() {
				content, err := f.call(t, t.Context(), "wait '$db/records.db' 'SELECT 1'; wait %1")
				done <- callResult{content, err}
			}()
			testutil.WaitFor(t, "the program waits for the job", func() bool { return clock.Pending() >= 2 })
			clock.Advance(toolcontract.ProgramInlineWait)
			returned := testutil.Receive(t, "the call returns", done)
			testutil.FailErr(t, "leave the call", returned.err)
			if len(call.ShownFires) != 0 {
				t.Fatalf("the call shows %v, which only the program's output holds", call.ShownFires)
			}
			testutil.FailErr(t, "let the job end", os.WriteFile(filepath.Join(f.Dir, "go"), nil, 0o600))
			if parks {
				settled := testutil.Receive(t, "the program settles", testutil.Receive(t, "the program parks", parking.parked).settled)
				testutil.FailErr(t, "settle the program", settled.err)
				if !slices.Contains(settled.shown, owedresults.KindWatchFire.End("fire")) {
					t.Fatalf("the program's result shows %v", settled.shown)
				}
			} else {
				var running command.RunningProgramResult
				testutil.FailErr(t, "decode the running program", json.Unmarshal([]byte(returned.content), &running))
				if handle := testutil.Receive(t, "the fire goes with the job", left); handle == "" || handle != running.Handle {
					t.Fatalf("the fire goes with job %q, want %q", handle, running.Handle)
				}
			}
			testutil.Receive(t, "the fire is released", released)
		})
	}
}
