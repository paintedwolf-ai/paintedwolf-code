package command

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

var findingsTable = queryengine.StoreKey{Store: "main", Table: "scan_findings"}

func findingsAt(position int64, states ...string) queryengine.EvalSnapshot {
	snap := queryengine.EvalSnapshot{
		Columns:  []string{"finding_id", "state"},
		Complete: true,
		Position: queryengine.PositionVector{Entries: map[queryengine.StoreKey]int64{findingsTable: position}},
	}
	for _, state := range states {
		snap.Rows = append(snap.Rows, queryengine.Row{
			Values: []sqlshape.ParamValue{sqlshape.TextParam("f1"), sqlshape.TextParam(state)}, Persistable: true,
		})
	}
	return snap
}

func findingsIn(state string) string {
	return "SELECT finding_id, state FROM scan_findings WHERE state = '" + state + "'"
}

func TestTheFirstOfTwoBackgroundWaitsEndsAWaitForEither(t *testing.T) {
	port, engine, eval := newTestWatchPort(t, queryengine.EvalSnapshot{})
	var fixed atomic.Bool
	eval.answer = func(sql string) queryengine.EvalSnapshot {
		if fixed.Load() && strings.Contains(sql, "'fixed'") {
			return findingsAt(2, "fixed")
		}
		return findingsAt(1)
	}

	registry := bgprocess.NewRegistry(bgprocess.Config{MaxBackground: 4}, bgprocess.Hooks{})
	supervisor := &ProgramSupervisor{Background: registry}
	jobs := supervisor.Jobs("session", "project")
	ctx, err := jobs.BeginProgram(t.Context(), ProgramJobOrigin{Tool: "command", ToolCallID: "call", RootSessionID: "session"})
	testutil.FailErr(t, "begin program", err)
	root := toolcontract.OperationInvocation{SessionID: "session", Identity: toolcontract.ExecutionIdentity{ProgramID: "call", ExecutionID: "call"}}
	wait := waitBuiltin(jobs, port, sameAddress, nil)
	handles, outputs := map[string]string{}, map[string]*bytes.Buffer{}
	_, err = supervisor.RunProgram(ctx, root, func(ctx context.Context) (toolcontract.ProducerResult, error) {
		for _, state := range []string{"open", "fixed"} {
			output := &bytes.Buffer{}
			handle, err := startJob(ctx, supervisor, root, func(ctx context.Context, _ string, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
				noteJobNative(ctx, []string{"wait"})
				return wait.Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields("wait", "$db/records.db", findingsIn(state))}, commandprogram.Streams{Output: output})
			})
			if err != nil {
				return toolcontract.ProducerResult{}, err
			}
			handles[state], outputs[state] = handle, output
		}
		return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted}, nil
	})
	testutil.FailErr(t, "start both waits", err)
	testutil.WaitFor(t, "both queries are watched", func() bool { return len(engine.LiveHandles("s1")) == 2 })

	ended := make(chan error, 1)
	var either toolcontract.ProducerResult
	go func() {
		var err error
		either, err = wait.Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields("wait", "-n", handles["open"], handles["fixed"])}, commandprogram.Streams{})
		ended <- err
	}()
	fixed.Store(true)
	engine.SignalAdvance(queryengine.AdvanceEvent{Kind: queryengine.AdvanceData, Store: findingsTable, Revision: 2})
	testutil.WaitFor(t, "the watch that has its answer ends", func() bool {
		engine.StepScheduler(t.Context())
		return len(engine.LiveHandles("s1")) == 1
	})
	testutil.FailErr(t, "wait for either", <-ended)
	if either.Status != 0 {
		t.Fatalf("a wait for either ends with %d", either.Status)
	}
	first, err := wait.Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields("wait", handles["fixed"])}, commandprogram.Streams{})
	testutil.FailErr(t, "collect the first", err)
	var fire watchFire
	testutil.FailErr(t, "decode "+outputs["fixed"].String(), json.Unmarshal(outputs["fixed"].Bytes(), &fire))
	if first.Status != 0 || len(fire.Rows) != 1 {
		t.Fatalf("the first wait ends with %d and prints %s", first.Status, outputs["fixed"])
	}

	testutil.FailErr(t, "end the other wait", registry.Lifecycle.Close(context.Background()))
	testutil.WaitFor(t, "the other watch ends with its job", func() bool { return len(engine.LiveHandles("s1")) == 0 })
	if outputs["open"].Len() != 0 {
		t.Fatalf("the other wait prints %s", outputs["open"])
	}
}

func TestAWaitEndsItsWatchWhenItsBasisChanges(t *testing.T) {
	port, engine, eval := newTestWatchPort(t, queryengine.EvalSnapshot{})
	eval.answer = func(string) queryengine.EvalSnapshot { return findingsAt(1) }
	narrower := port.Route
	narrower.VisibilityFingerprint = "vis-2"
	var narrowed atomic.Bool
	wide := port.Route
	port.RouteFunc = func(context.Context) (queryengine.RouteContext, error) {
		if narrowed.Load() {
			return narrower, nil
		}
		return wide, nil
	}

	var output bytes.Buffer
	ended := make(chan error, 1)
	go func() {
		_, err := waitBuiltin(nil, port, sameAddress, nil).Invoke(t.Context(), commandprogram.OperationRequest{Argv: argvFields("wait", "$db/records.db", findingsIn("open"))}, commandprogram.Streams{Output: &output})
		ended <- err
	}()
	testutil.WaitFor(t, "the query is watched", func() bool { return len(engine.LiveHandles("s1")) == 1 })
	narrowed.Store(true)
	engine.SignalAdvance(queryengine.AdvanceEvent{Kind: queryengine.AdvanceVisibility, VisibilityReason: queryengine.VisReadGrantChanged, NewRoute: &narrower})
	testutil.WaitFor(t, "the watch ends", func() bool {
		engine.StepScheduler(t.Context())
		return len(engine.LiveHandles("s1")) == 0
	})
	testutil.FailErr(t, "wait", <-ended)
	var fire watchFire
	testutil.FailErr(t, "decode "+output.String(), json.Unmarshal(output.Bytes(), &fire))
	if fire.Reason != queryengine.DeliveryBasisChanged || fire.VisibilityReason != queryengine.VisReadGrantChanged || len(fire.Rows) != 0 {
		t.Fatalf("the wait prints %s", output.String())
	}
}
