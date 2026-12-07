package command_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBR09ReadOnlyCommandAdmittedAndSessionReplay211441Refused(t *testing.T) {
	f := newAskComposedFixture(t)
	f.askMode = false
	f.sessionMode = api.SessionModeAgent

	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, profiles)
	f.Boundary, f.Runtime.Boundary = boundary, boundary
	f.Runtime.Executor = toolexecution.NewExecutor(toolprofiles.NewProfilePolicyEngine(boundary), f.Runtime.Registry, prompts.CoordinatorProfileID)

	testutil.FailErr(t, "write README.md", os.WriteFile(filepath.Join(f.Dir, "README.md"), []byte("hello coordinating mode\n"), 0o644))

	for _, surf := range []string{
		surface.SurfaceImplementPark,
		surface.SurfaceImplementDispatch,
		surface.SurfaceImplementOverlayReview,
	} {
		f.Configure = func(tc *tools.ToolContext) {
			tc.Identity.Agent = prompts.CoordinatorProfileID
			tc.Source.AskMode, tc.Source.ReadOnly = false, false
			tc.Turn.TurnSurfaceID = surf
			tc.Turn.TurnOfferedToolNames = []string{"command"}
			tc.Turn.TurnPrograms = toolreach.TableFromPrograms(func(string) bool { return true })
			tc.Turn.WorkersInFlight = 1
			tc.Turn.ResultsPending = 1
			tc.Turn.DirectWorkReturns = true
		}

		// Read-only commands are admitted on park, dispatch, and review.
		raw, callErr := f.Call(t, t.Context(), "cat README.md")
		testutil.FailErr(t, surf+" cat README.md", callErr)
		out := decodeOutcome(t, raw)
		if out.Refusal != nil || out.Status != 0 || !strings.Contains(out.Stdout, "hello coordinating mode") {
			t.Fatalf("%s: read-only cat failed: outcome=%+v raw=%s", surf, out, raw)
		}

		// Session replay at 21:14:41: mkdir -p Books && curl ... -> COORDINATOR_ORCHESTRATE_WRITE_DENIED
		// with workers_in_flight=1, results_pending=1, direct_work_returns=true.
		refusedRaw, refusedErr := f.Call(t, t.Context(), "mkdir -p Books && curl https://example.com")
		if refusedErr != nil {
			t.Fatalf("%s: mkdir&&curl call err = %v (raw=%s)", surf, refusedErr, refusedRaw)
		}
		refusedOut := decodeOutcome(t, refusedRaw)
		if refusedOut.Refusal == nil || refusedOut.Refusal.Code != "COORDINATOR_ORCHESTRATE_WRITE_DENIED" {
			t.Fatalf("%s: mkdir&&curl refusal = %+v, want COORDINATOR_ORCHESTRATE_WRITE_DENIED (raw=%s)", surf, refusedOut.Refusal, refusedRaw)
		}
		if refusedOut.Refusal.Details["workers_in_flight"] != float64(1) ||
			refusedOut.Refusal.Details["results_pending"] != float64(1) ||
			refusedOut.Refusal.Details["direct_work_returns"] != true {
			t.Fatalf("%s: refusal details = %+v, want workers_in_flight=1 results_pending=1 direct_work_returns=true", surf, refusedOut.Refusal.Details)
		}

		// Write redirect inside command -> COORDINATOR_ORCHESTRATE_WRITE_DENIED.
		redirRaw, redirErr := f.Call(t, t.Context(), "echo hi > out.txt")
		if redirErr != nil {
			t.Fatalf("%s: redirect call err = %v (raw=%s)", surf, redirErr, redirRaw)
		}
		redirOut := decodeOutcome(t, redirRaw)
		if redirOut.Refusal == nil || redirOut.Refusal.Code != "COORDINATOR_ORCHESTRATE_WRITE_DENIED" {
			t.Fatalf("%s: redirect refusal = %+v, want COORDINATOR_ORCHESTRATE_WRITE_DENIED (raw=%s)", surf, redirOut.Refusal, redirRaw)
		}
	}

	// On implement_investigate, mkdir -p Books is admitted past effect & surface gates
	// (reaches the fixture's mock mkdir owner instead of refusing with COORDINATOR_ORCHESTRATE_WRITE_DENIED).
	f.Configure = func(tc *tools.ToolContext) {
		tc.Identity.Agent = prompts.CoordinatorProfileID
		tc.Source.AskMode, tc.Source.ReadOnly = false, false
		tc.Turn.TurnSurfaceID = toolcontract.SurfaceImplementInvestigate
		tc.Turn.TurnOfferedToolNames = []string{"command"}
		tc.Turn.TurnPrograms = toolreach.TableFromPrograms(func(string) bool { return true })
	}
	invRaw, invErr := f.Call(t, t.Context(), "mkdir -p Books")
	if invErr == nil {
		invOut := decodeOutcome(t, invRaw)
		if invOut.Refusal != nil && invOut.Refusal.Code == "COORDINATOR_ORCHESTRATE_WRITE_DENIED" {
			t.Fatalf("implement_investigate mkdir must not refuse with COORDINATOR_ORCHESTRATE_WRITE_DENIED: %+v", invOut.Refusal)
		}
	} else if !strings.Contains(invErr.Error(), "mkdir must not execute in Ask mode") {
		t.Fatalf("implement_investigate mkdir unexpected err = %v (raw=%s)", invErr, invRaw)
	}
}
