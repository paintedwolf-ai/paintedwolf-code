package watchcommand

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/recordrelations"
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
	engine.ReconsiderVisibility(t.Context())
	testutil.WaitFor(t, "the watch ends", func() bool {
		step(t, engine)
		return len(engine.LiveHandles("s1")) == 0
	})
	testutil.FailErr(t, "wait", <-ended)
	var fire watchFire
	testutil.FailErr(t, "decode "+output.String(), json.Unmarshal(output.Bytes(), &fire))
	if fire.Reason != queryengine.DeliveryBasisChanged || len(fire.Rows) != 0 {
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

// A query without an answer says so and why, before a wait blocks and when a
// subscription starts. What it waits for comes later on its output.
func TestAQueryWithoutAnAnswerSaysWhy(t *testing.T) {
	for _, words := range [][]string{{"wait"}, {"subscribe", "--change"}} {
		t.Run(words[0], func(t *testing.T) {
			port, _, eval := newTestWatchPort(t, queryengine.EvalSnapshot{})
			eval.answer = func(string) queryengine.EvalSnapshot {
				snap := findingsAt(1)
				snap.Complete = false
				snap.Gaps = []queryengine.Gap{{Relation: "scan_findings", Reason: recordrelations.ReasonShallowHistory}}
				return snap
			}
			var output, unknown bytes.Buffer
			_, err := run(t.Context(), port, time.Millisecond, commandprogram.Streams{Output: &output, Error: &unknown}, append(words, "$db/records.db", findingsIn("open"))...)
			testutil.FailErr(t, words[0], err)
			var told struct {
				Answer string `json:"answer"`
				queryengine.Undecided
			}
			line, _, _ := strings.Cut(unknown.String(), "\n")
			testutil.FailErr(t, "decode "+unknown.String(), json.Unmarshal([]byte(line), &told))
			want := []queryengine.Gap{{Relation: "scan_findings", Reason: recordrelations.ReasonShallowHistory}}
			if told.Answer != "unknown" || told.InputsChanging || !slices.Equal(told.Incomplete, want) {
				t.Fatalf("it says %s, want the gap %+v", line, want)
			}
		})
	}
}
