package turnclock

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// runningEdges records each published running state of one root's clock.
type runningEdges struct {
	mu      sync.Mutex
	root    string
	running []bool
}

func (r *runningEdges) ObserveTurnClock(ev api.TurnClock) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ev.SessionID == r.root {
		r.running = append(r.running, ev.Running)
	}
}

func (r *runningEdges) snapshot() []bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.running)
}

type doneEdge int

const (
	doneBeforeSuccessor doneEdge = iota
	doneAfterSuccessor
	doneMissed
)

func (d doneEdge) String() string {
	return [...]string{"done before successor", "done after successor", "done missed"}[d]
}

// A host-owed wait held by either session of a tree restores the durable
// clock, accrues onto it until the holding session begins a run or settles,
// and publishes one start and one stop edge, whatever order the done edge
// takes.
func TestWaitLeaseCountsOntoTheDurableClockUntilItsSessionMovesOn(t *testing.T) {
	for _, holderIsChild := range []bool{false, true} {
		for _, done := range []doneEdge{doneBeforeSuccessor, doneAfterSuccessor, doneMissed} {
			for _, successor := range []bool{false, true} {
				name := fmt.Sprintf("child=%t/%s/successor=%t", holderIsChild, done, successor)
				t.Run(name, func(t *testing.T) {
					checkWaitLeaseLifecycle(t, holderIsChild, done, successor)
				})
			}
		}
	}
}

func checkWaitLeaseLifecycle(t *testing.T, holderIsChild bool, done doneEdge, successor bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		repos := storetest.New(t, testdbseed.DefaultProjectID)
		ctx := t.Context()
		root, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create root", err)
		child, err := repos.Sessions.CreateChild(ctx, root, api.SpawnChildRequest{AgentType: orchestration.ProfilePathExplorer})
		testutil.FailErr(t, "create child", err)
		t.Cleanup(func() { progress.ForgetClock(root.ID) })
		opening := uuid.NewString()
		testutil.FailErr(t, "append opening prompt", repos.Transcript.AppendMessages(ctx, root.ID, api.Message{
			ID: opening, Role: api.MessageRoleUser, Content: "watch the run", Origin: api.MessageOriginUser, CreatedAt: time.Now().UTC(),
		}))
		settled := time.Now().UTC()
		testutil.FailErr(t, "put durable clock", repos.Turns.PutTurnClock(ctx, store.TurnClock{
			SessionID: root.ID, OpeningMessageID: opening, ActiveMs: 5000, WorkMs: 4000, SettledAt: &settled,
		}))
		edges := &runningEdges{root: root.ID}
		clocks := New(repos.Sessions, repos.Turns)
		clocks.Publisher = &events.Publisher{TurnClockObserver: edges}

		holder, other := root.ID, child.ID
		if holderIsChild {
			holder, other = child.ID, root.ID
		}
		running := func(step string, wantEdges ...bool) {
			t.Helper()
			if !progress.Clock(root.ID).Running() {
				t.Fatalf("%s: the clock stopped while a wait counts", step)
			}
			if got := edges.snapshot(); !slices.Equal(got, wantEdges) {
				t.Fatalf("%s: running edges %v, want %v", step, got, wantEdges)
			}
		}

		clocks.Lease(ctx, holder, "parked", true)
		if clock := progress.Clock(root.ID); clock.ActiveMs != 5000 || clock.WorkMs != 4000 || clock.OpeningMessageID != opening {
			t.Fatalf("opened lease clock = %+v, want the durable clock restored", clock)
		}
		running("lease opens", true)
		clocks.Lease(ctx, other, "other", true)
		clocks.Lease(ctx, holder, "parked", true) // delivering
		time.Sleep(2 * time.Second)
		running("repeated active edges", true)

		if done == doneBeforeSuccessor {
			clocks.Lease(ctx, holder, "parked", false)
			running("done edge", true)
		}
		if successor {
			finish := clocks.Begin(ctx, holder, false)
			running("successor begins", true)
			time.Sleep(time.Second)
			if done == doneAfterSuccessor {
				clocks.Lease(ctx, holder, "parked", false)
			}
			finish()
			running("successor finishes", true)
		} else if done == doneAfterSuccessor {
			clocks.Lease(ctx, holder, "parked", false)
		}
		clocks.SessionIdle(ctx, holder)
		running("holder settles while the other session still waits", true)
		time.Sleep(time.Second)
		clocks.Lease(ctx, other, "other", false)
		clocks.SessionIdle(ctx, other)

		if got := edges.snapshot(); !slices.Equal(got, []bool{true, false}) {
			t.Fatalf("running edges %v, want one start and one stop", got)
		}
		want := int64(5000 + 3000)
		if successor {
			want += 1000
		}
		clock := progress.Clock(root.ID)
		if clock.Running() || clock.ActiveMs != want || clock.WorkMs != want-1000 {
			t.Fatalf("settled clock = %+v, want stopped at %d ms active", clock, want)
		}
		durable, ok, err := repos.Turns.LatestTurnClock(ctx, root.ID)
		testutil.FailErr(t, "read durable clock", err)
		if !ok || durable.ActiveMs != want || durable.RunningAt != nil {
			t.Fatalf("durable clock = %+v, want stopped at %d ms active", durable, want)
		}
	})
}
