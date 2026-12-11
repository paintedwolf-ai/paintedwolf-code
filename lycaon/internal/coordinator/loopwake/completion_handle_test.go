package loopwake

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
)

func TestWaitRepairsOwnedWatchConditionAndParks(t *testing.T) {
	ctx := t.Context()
	clock := newWW03ManualClock(time.Now().UTC())
	loop, leases, reg := ww03WaitFixture(t, clock, nil, nil)
	deps := processCycleLoopDeps(true)
	deps.ProcessState = func(_ string, handle string) (bool, bool) { return handle == "command-1", true }
	deps.ProcessSubject = func(sessionID, handle string) string {
		if sessionID == "s1" && handle == "command-1" {
			return "go test ./worker"
		}
		return ""
	}
	loop.SetDeps(deps)
	watches := watch.NewStore(leases.DB, clock)
	loop.Subscriptions.SetWatchStore(watches)
	owner := watch.Owner{SessionID: "s1", ProjectID: testdbseed.DefaultProjectID}
	handoff, err := watches.HandoffDerivedCommand(ctx, owner, watch.Authority{RootSessionID: owner.SessionID}, "command-1", 0)
	testutil.FailErr(t, "handoff running command", err)
	out := &tools.ToolInvocationOut{}
	tc := tools.ToolContext{Effects: tools.InvocationEffects{Out: out}, Identity: tools.InvocationIdentity{SessionID: "s1", ProjectID: owner.ProjectID, Agent: "coordinator", ToolCallID: "wait-1"}}
	const reason = "Wait for <stdout> & <stderr>"
	args := map[string]any{
		"reason":         reason,
		"until_complete": true,
		"conditions":     []any{map[string]any{"kind": "process_done", "handles": []any{handoff.WatchHandle}}},
	}
	run := func(tc tools.ToolContext) (string, error) { return reg.Run(ctx, "wait", args, tc) }
	other := tc
	other.Identity.SessionID = "foreign"
	_, err = run(other)
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Data["replacement_args_json"] != nil {
		t.Fatalf("foreign wait returned %v", err)
	}
	_, err = run(tc)
	reject := toolrejection.AsToolReject(err)
	if reject == nil {
		t.Fatalf("mismatched wait returned %v", err)
	}
	raw, ok := reject.Data["replacement_args_json"].(string)
	if !ok || !strings.Contains(raw, "watch_match") || !strings.Contains(raw, reason) {
		t.Fatalf("wait recovery %+v", reject)
	}
	var repaired map[string]any
	testutil.FailErr(t, "decode suggested arguments", json.Unmarshal([]byte(raw), &repaired))
	result, err := reg.Run(ctx, "wait", repaired, tc)
	testutil.FailErr(t, "park on corrected condition", err)
	if !strings.Contains(result, "parked") {
		t.Fatalf("wait result %s", result)
	}
	if out.DisplaySubject != "completion of go test ./worker" {
		t.Fatalf("resolved wait target = %q", out.DisplaySubject)
	}
	clock.Advance(watch.DefaultLifetime + time.Hour)
	_, err = run(tc)
	if reject := toolrejection.AsToolReject(err); reject == nil || !strings.Contains(reject.Error(), "expired") && !strings.Contains(fmt.Sprint(reject.Data["reason"]), "expired") {
		t.Fatalf("expired handle: %v", err)
	}
}

func TestWatchWaitSubjectPreservesAlternatives(t *testing.T) {
	loop := NewLoopEngine()
	deps := processCycleLoopDeps(true)
	deps.ProcessSubject = func(_, handle string) string {
		if handle == "job" {
			return "build docs"
		}
		return ""
	}
	loop.SetDeps(deps)
	got := watchWaitSubject(loop.Subscriptions, "s", []awaitstore.Condition{
		{Kind: "watch_match", Handles: []string{"watch-2"}},
		{Kind: "port_ready", Port: 8080},
	}, []awaitstore.Condition{
		{Kind: "process_output", Handle: "job"},
		{Kind: "process_done", Handles: []string{"expired"}},
		{Kind: "process_done"},
	})
	if got != "output from build docs or completion of a background command or completion of a background command or When port 8080 is ready" {
		t.Errorf("wait target = %q", got)
	}
}
