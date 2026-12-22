package terminal

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

func TestLifecycleRejectionRetainsProcessKindAndCapacity(t *testing.T) {
	capacity := &bgprocess.BackgroundCapacityError{Limit: 9, TerminalIDs: []string{"pty-1"}, CommandHandles: []string{"command-1"}}
	for _, tc := range []struct {
		err    error
		code   string
		reason string
	}{
		{bgprocess.ErrNotPTY, "TERMINAL_NOT_FOUND", "not_pty"},
		{bgprocess.ErrProcessNotFound, "TERMINAL_NOT_FOUND", "not_found"},
		{bgprocess.ErrProcessNotRunning, "TERMINAL_NOT_RUNNING", "not_running"},
		{capacity, "TERMINAL_CAP_REACHED", "cap_reached"},
	} {
		reject := toolrejection.AsToolReject(mapTerminalLifecycleReject(tc.err, "fixture-id"))
		if reject == nil || reject.Code.String() != tc.code || reject.Data["terminal_failure"] != tc.reason || reject.Data["terminal_not_pty"] != errors.Is(tc.err, bgprocess.ErrNotPTY) || reject.Data["id"] != "fixture-id" {
			t.Fatalf("lifecycle observation for %v: %+v", tc.err, reject)
		}
		if errors.Is(tc.err, capacity) && (reject.Data["background_limit"] != capacity.Limit || !reflect.DeepEqual(reject.Data["live_terminal_ids"], capacity.TerminalIDs) || !reflect.DeepEqual(reject.Data["live_command_handles"], capacity.CommandHandles)) {
			t.Fatalf("capacity observation lost admission state: %+v", reject.Data)
		}
	}
}

// A platform without a PTY backend wraps ErrPTYUnsupported; every lifecycle
// path maps it to one typed refusal on any build OS.
func TestLifecycleRejectionMapsMissingPTYBackend(t *testing.T) {
	err := fmt.Errorf("start: %w", lycexec.ErrPTYUnsupported)
	reject := toolrejection.AsToolReject(mapTerminalLifecycleReject(err, "fixture-id"))
	if reject == nil || reject.Code != policycode.TerminalUnsupported || reject.Data["reason"] != "pty_unsupported" {
		t.Fatalf("missing PTY backend: %+v", reject)
	}
}

func TestTerminalClosePayloadReportsUnconfirmedStopAndConfirmedExit(t *testing.T) {
	unconfirmed := terminalClosePayload(tools.ToolContext{}, "term-1", bgprocess.PTYCloseResult{
		Running:  true,
		Liveness: api.JobLivenessUnknown,
	})
	raw, err := literaljson.Marshal(unconfirmed)
	if err != nil {
		t.Fatalf("marshal unconfirmed close: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal unconfirmed close: %v", err)
	}
	if got["running"] != true || got["liveness"] != string(api.JobLivenessUnknown) || got["closed"] != true {
		t.Fatalf("unconfirmed terminal_close JSON = %v, want running=true liveness=unknown closed=true", got)
	}
	if _, hasExit := got["exit_code"]; hasExit {
		t.Fatalf("unconfirmed terminal_close JSON unexpectedly carried exit_code: %v", got)
	}

	code := 0
	confirmed := terminalClosePayload(tools.ToolContext{}, "term-2", bgprocess.PTYCloseResult{ExitCode: &code})
	rawConfirmed, err := literaljson.Marshal(confirmed)
	if err != nil {
		t.Fatalf("marshal confirmed close: %v", err)
	}
	var gotConfirmed map[string]any
	if err := json.Unmarshal(rawConfirmed, &gotConfirmed); err != nil {
		t.Fatalf("unmarshal confirmed close: %v", err)
	}
	if _, hasRunning := gotConfirmed["running"]; hasRunning {
		t.Fatalf("confirmed terminal_close JSON unexpectedly carried running: %v", gotConfirmed)
	}
	if _, hasLiveness := gotConfirmed["liveness"]; hasLiveness {
		t.Fatalf("confirmed terminal_close JSON unexpectedly carried liveness: %v", gotConfirmed)
	}
	if gotConfirmed["exit_code"] != float64(0) || gotConfirmed["closed"] != true {
		t.Fatalf("confirmed terminal_close JSON = %v, want exit_code=0 closed=true", gotConfirmed)
	}
}

func TestTerminalClosePreservesRunningInRefusalAttribution(t *testing.T) {
	boundary := confine.Boundary{Applied: true}
	denied := []confine.EgressHost{{Host: "blocked.example", Port: 443, Allowed: false}}

	// Incomplete shutdown: terminal remains running with unknown liveness.
	runningOut := &tools.ToolInvocationOut{}
	runningCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-1"},
		Effects:  tools.InvocationEffects{Out: runningOut},
	}
	unconfirmed := terminalClosePayload(runningCtx, "term-1", bgprocess.PTYCloseResult{
		Running:  true,
		Liveness: api.JobLivenessUnknown,
		Boundary: boundary,
		Network:  denied,
	})
	if unconfirmed.BoundaryRefusal != string(confine.AttributionSubject) {
		t.Fatalf("unconfirmed BoundaryRefusal = %q, want %q", unconfirmed.BoundaryRefusal, confine.AttributionSubject)
	}
	if !runningOut.Facts.Confine.Running {
		t.Fatal("unconfirmed close dropped Running=true from stamped confinement observation")
	}
	if runningOut.Facts.Confine.Destination != "blocked.example" || runningOut.Facts.Confine.Port != 443 {
		t.Fatalf("unconfirmed destination = %q:%d, want blocked.example:443", runningOut.Facts.Confine.Destination, runningOut.Facts.Confine.Port)
	}

	// Confirmed exit: terminal is no longer running.
	code := 0
	stoppedOut := &tools.ToolInvocationOut{}
	stoppedCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-1"},
		Effects:  tools.InvocationEffects{Out: stoppedOut},
	}
	confirmed := terminalClosePayload(stoppedCtx, "term-2", bgprocess.PTYCloseResult{
		ExitCode: &code,
		Boundary: boundary,
		Network:  denied,
	})
	if confirmed.BoundaryRefusal != string(confine.AttributionSubject) {
		t.Fatalf("confirmed BoundaryRefusal = %q, want %q", confirmed.BoundaryRefusal, confine.AttributionSubject)
	}
	if stoppedOut.Facts.Confine.Running {
		t.Fatal("confirmed close unexpectedly marked stamped confinement observation Running=true")
	}
	if stoppedOut.Facts.Confine.Destination != "blocked.example" || stoppedOut.Facts.Confine.Port != 443 {
		t.Fatalf("confirmed destination = %q:%d, want blocked.example:443", stoppedOut.Facts.Confine.Destination, stoppedOut.Facts.Confine.Port)
	}
}
