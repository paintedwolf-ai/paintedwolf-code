package conformance_test

import (
	"context"
	"encoding/json"
	"runtime/pprof"
	"runtime/trace"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/commandconformance"
)

type contractPhases map[string]time.Duration

// measure records elapsed time and labels CPU and execution traces for this case phase.
func (p contractPhases) measure(t *testing.T, phase string, work func()) {
	started := time.Now()
	pprof.Do(t.Context(), pprof.Labels("case", t.Name(), "phase", phase), func(ctx context.Context) {
		trace.WithRegion(ctx, phase, work)
	})
	p[phase] += time.Since(started)
}

// runMeasuredR11Case mirrors the unapproved path of runCaseWithRecommendedApprovals
// on the measurement branch so the shared conformance harness stays at the base.
func (r *conformanceRunner) runMeasuredR11Case(t *testing.T, c commandconformance.Case, phases contractPhases) runtimeObservation {
	t.Helper()
	var dir string
	phases.measure(t, "fixture", func() {
		r.model.use(t, c)
		dir = r.seedWorkspace(t, c)
	})
	projectID := uuid.NewString()
	var sessionID string
	phases.measure(t, "project_session", func() {
		testdbseed.InsertProjectRoot(t, r.h.DB, projectID, dir)
		sess, err := r.h.Store.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: projectID}, projectID)
		testutil.FailErr(t, "create session", err)
		sessionID = sess.ID
		testutil.FailErr(t, "set implementer agent", r.h.Sessions.Manager.Chats.SetAgentType(t.Context(), sessionID, "implementer"))
	})
	phases.measure(t, "seed_progress", func() {
		r.h.SeedProgress(t, t.Context(), sessionID)
	})
	phases.measure(t, "prompt", func() {
		_, err := r.h.Sessions.Manager.Submissions.Prompt(t.Context(), sessionID, "run case "+c.ID)
		testutil.FailErr(t, "prompt conformance case", err)
	})

	obs := runtimeObservation{Roots: workspaceRoots(dir)}
	var content string
	phases.measure(t, "transcript", func() {
		content = r.toolResult(t, sessionID, "call-"+c.ID)
	})
	phases.measure(t, "settlement", func() {
		if strings.Contains(content, `"program_id"`) {
			_, body, _ := strings.Cut(content, "{")
			body = "{" + body
			dec := json.NewDecoder(strings.NewReader(body))
			testutil.FailErr(t, "decode program outcome", dec.Decode(&obs.Outcome))
			if obs.Outcome.State == "parked" {
				var parked command.ParkedProgramResult
				testutil.FailErr(t, "decode parked program", json.NewDecoder(strings.NewReader(body)).Decode(&parked))
				var winner awaitstore.Condition
				testutil.WaitFor(t, "the program settles, answering its approvals", func() bool {
					var raw string
					testutil.FailErr(t, "read program settlement", r.h.DB.QueryRowContext(t.Context(), `SELECT coalesce(winner_json,'') FROM wait_leases WHERE id=?`, parked.LeaseID).Scan(&raw))
					if raw == "" {
						return false
					}
					testutil.FailErr(t, "decode settlement", json.Unmarshal([]byte(raw), &winner))
					return true
				})
				if winner.ProgramID != parked.ProgramID || winner.Kind != "program_done" {
					t.Fatalf("wrong program settlement: %+v", winner)
				}
				testutil.FailErr(t, "decode settled program", json.Unmarshal([]byte(winner.Report), &obs.Outcome))
			}
			if obs.Outcome.State == "running" {
				var running command.RunningProgramResult
				testutil.FailErr(t, "decode running program", json.NewDecoder(strings.NewReader(body)).Decode(&running))
				obs.Outcome = r.joinRunningProgram(t, projectID, sessionID, running)
			}
		} else {
			obs.TopLevelReject = content
		}
	})
	phases.measure(t, "read_observations", func() {
		receipts := r.queryChildReceipts(t, sessionID)
		obs.Files = trackedFiles(t, dir, c.Tracked)
		obs.ChildReceipts, obs.NativeGaps = receipts.Children, receipts.Gaps
	})

	return obs
}
