package session

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	confinefixture "github.com/lycaon/lycaon/internal/testsetup/confine"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

// A generator that writes a protected file and reads it back is refused, and the
// file it just made raises no question. A file from before does, and so does one
// asked for by name. After either approval the same command gets through.
func TestAGeneratedProtectedFileAsksOnlyOnceItMatters(t *testing.T) {
	if testing.Short() {
		t.Skip("applied confinement is slow to set up")
	}
	testutil.RequireConfinement(t, confine.Available())
	admissiontest.Enable(t)
	confinetest.StartBroker(t)
	confinefixture.RequireRefusalReports(t)
	self, err := os.Executable()
	testutil.FailErr(t, "os.Executable", err)
	locations, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load protected names", err)
	const generator = `set -e; mkdir -p "$1"; printf 'KEY=\n' >"$1/.env"; cat "$1/.env" >"$1/config"; echo generated`

	for _, startsAnew := range []bool{false, true} {
		t.Run(map[bool]string{false: "folder kept", true: "folder removed"}[startsAnew], func(t *testing.T) {
			project := fspath.CanonicalPath(t.TempDir())
			app := filepath.Join(project, "app")
			secret := filepath.Join(app, ".env")
			f := newCapabilityReviewFixture(t, true)
			ask := command.SandboxWriteRootAsk{
				SessionID: f.context.Identity.SessionID, ProjectID: f.context.Identity.ProjectID,
				ToolCallID: "generate", ProjectDir: project, ToolName: "command", Command: "generate app",
			}
			run := func() (string, bool, confine.SandboxRefusals) {
				t.Helper()
				c, ok := confine.DefaultConfinement(hitl.ActionConfineRequest(hitl.ActionConfineInputs{
					Roots:         []string{project},
					ReadDenyNames: confine.ReadDenyNames{Below: []string{project}, Names: locations.ProtectedNames(sensitivepath.ModeRead)},
					PathGrants:    f.checkpoints.authority.PathGrants(ask.SessionID, ask.ProjectID),
				}))
				if !ok {
					t.Fatal("no confinement was built")
				}
				lease, err := confine.BindAction(c, confine.EgressCommand{SessionID: ask.SessionID, ToolName: "command", CommandLine: ask.Command})
				testutil.FailErr(t, "bind action", err)
				defer lease.Close(t.Context())
				cmd, cleanup, err := confinetest.Command(context.Background(), self, "/bin/sh", []string{"-c", generator, "generate", app}, *c)
				testutil.FailErr(t, "build confined command", err)
				defer cleanup()
				out, runErr := cmd.CombinedOutput()
				return string(out), runErr == nil, lease.SettledRefusals(t.Context())
			}

			out, finished, refusals := run()
			t.Logf("first run: %q, refusals %+v", out, refusals.Refusals)
			if finished {
				t.Fatal("the run read a protected file nobody approved")
			}
			broker := &WriteRootCheckpointBroker{
				Checkpoints: f.checkpoints, Runtime: f.checkpoints.write, ReadRuntime: f.checkpoints.read, Authority: f.checkpoints.authority, Locations: locations,
			}
			review := func(refusals confine.SandboxRefusals) {
				broker.ReviewPathRefusals(t.Context(), command.PathRefusalReview{
					SandboxWriteRootAsk: ask, ActionID: "generate-action",
					Observation: confine.Observation{
						Applied: true, TerminationReason: "exited", FailedStages: []string{ask.Command}, Refusals: refusals,
					},
				})
			}
			review(refusals)
			if len(f.checkpoints.requests) != 0 {
				t.Fatalf("a file the run just made led to %d questions", len(f.checkpoints.requests))
			}
			if startsAnew {
				testutil.FailErr(t, "remove generated folder", os.RemoveAll(app))
				if _, err := broker.AuthorizeRead(t.Context(), command.SandboxReadPathAsk{
					SessionID: ask.SessionID, ProjectID: ask.ProjectID, ToolCallID: "by-name", ProjectDir: project,
					ToolName: ask.ToolName, Command: ask.Command, ProposedReadPath: secret,
				}); err != nil {
					t.Fatalf("ask for the file by name: %v", err)
				}
			} else {
				_, finished, refusals := run()
				if finished {
					t.Fatal("the second run read a protected file nobody approved")
				}
				review(refusals)
			}
			if len(f.checkpoints.requests) != 1 {
				t.Fatalf("got %d questions, want 1", len(f.checkpoints.requests))
			}
			plan := f.checkpoints.requests[0].ApprovalPlan
			t.Logf("question: %+v, subject %+v", plan.Presentation, plan.Subject)
			if slices.Contains(plan.Reasons, api.GateOutsideRootsRead) || strings.Contains(plan.Subject.Title, "outside") {
				t.Errorf("the question calls a file of the project outside it: %q, reasons %v", plan.Subject.Title, plan.Reasons)
			}
			if len(plan.PathSubjects) != 1 || plan.PathSubjects[0].Path != secret || plan.PathSubjects[0].Access != pathgrant.AccessRead || plan.PathSubjects[0].Folder {
				t.Fatalf("the question is not about exactly %s: %+v", secret, plan.PathSubjects)
			}

			if out, finished, refusals := run(); !finished {
				t.Fatalf("the approved run failed: %q, refusals %+v", out, refusals.Refusals)
			}
		})
	}
}
