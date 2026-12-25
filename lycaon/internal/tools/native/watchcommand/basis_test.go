package watchcommand

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testutil"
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
		_, err := run(t.Context(), port, 0, commandprogram.Streams{Output: &output}, "wait", "$db/records.db", findingsIn("open"))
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

func TestAWaitEndsItsWatchWhenItIsCanceled(t *testing.T) {
	port, engine, eval := newTestWatchPort(t, queryengine.EvalSnapshot{})
	eval.answer = func(string) queryengine.EvalSnapshot { return findingsAt(1) }
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() {
		_, err := run(ctx, port, 0, commandprogram.Streams{}, "wait", "$db/records.db", findingsIn("open"))
		ended <- err
	}()
	testutil.WaitFor(t, "the query is watched", func() bool { return len(engine.LiveHandles("s1")) == 1 })
	cancel()
	if err := testutil.Receive(t, "the wait returns", ended); !errors.Is(err, context.Canceled) {
		t.Fatalf("the wait ends with %v", err)
	}
	if live := engine.LiveHandles("s1"); len(live) != 0 {
		t.Fatalf("still watched: %v", live)
	}
}
