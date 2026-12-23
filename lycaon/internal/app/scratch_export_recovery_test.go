package app

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/sessions"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	"github.com/lycaon/lycaon/internal/session/turnexecution"
	"github.com/lycaon/lycaon/internal/session/turnguards"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
)

const interruptedPayload = "external fetched payload\n"

// interruptedExport is one session of the boot recovery fixture and where its
// export stood when the host stopped.
type interruptedExport struct {
	id, name string
	// visible is true when the file had its name and false when the export was
	// still waiting for the last permission check.
	visible bool
	surface string
	askMode bool
	want    policycode.Code
	dirs    scratch.Directories
}

type stoppingOutcomes struct{}

func (stoppingOutcomes) RecordExportOutcome(context.Context, string, string, scratchexport.ExportOutcome) error {
	panic("host stopped")
}

// interrupt runs the export up to where the host stopped.
func (s *interruptedExport) interrupt(t *testing.T) {
	t.Helper()
	asked := 0
	defer func() {
		if recover() == nil {
			t.Fatalf("%s: the export was not interrupted", s.id)
		}
	}()
	_, err := scratchexport.NewService(nil, stoppingOutcomes{}).Publish(t.Context(), scratchexport.ServiceRequest{
		SessionID:    s.id,
		InvocationID: "call-" + s.id,
		SurfaceID:    s.surface,
		ScratchRoot:  s.dirs.Scratch,
		HostMetaRoot: s.dirs.ExportMeta,
		Destination:  "interrupted.txt",
		Origin:       scratchexport.OriginInput{Custody: scratchexport.CustodyExternal, SourceTool: "fetch_url"},
		AuthorizeWrite: func(context.Context, scratch.Destination) error {
			if asked++; asked > 1 && !s.visible {
				panic("host stopped")
			}
			return nil
		},
		Frame: func(limit int64) (scratchexport.FramedPayload, error) {
			return scratchexport.FrameText([]byte(interruptedPayload), limit, false, nil)
		},
	})
	t.Errorf("%s: export returned %v", s.id, err)
}

// noWorkspace is a session without project folders.
type noWorkspace struct{ turnguards.Workspace }

// A start of the host finishes each session's interrupted export once. A file
// that is not visible yet appears only if the session may write it now, on the
// surface the call was made on, and sessions without one are left alone.
func TestBootFinishesInterruptedExportsTheSessionMayStillWrite(t *testing.T) {
	ctx := t.Context()
	stateRoot := t.TempDir()
	database := testdbfixture.OpenPath(t, filepath.Join(stateRoot, "recovery.db"))
	testdbseed.InsertProject(t, database, "proj-rec")
	cases := []*interruptedExport{
		{id: "sess-visible", name: "alpha", visible: true, surface: toolcontract.SurfaceImplementInvestigate, askMode: true},
		{id: "sess-allowed", name: "beta", surface: toolcontract.SurfaceImplementInvestigate},
		{id: "sess-surface", name: "gamma", surface: "implement_routing", want: policycode.ScratchExportWriteDenied},
		{id: "sess-ask", name: "delta", surface: toolcontract.SurfaceImplementInvestigate, askMode: true, want: policycode.ScratchExportWriteDenied},
	}
	names := recoveryTestNames{bySession: map[string]string{"sess-idle": "idle"}, byName: map[string]string{"idle": "sess-idle"}}
	for _, s := range cases {
		names.bySession[s.id], names.byName[s.name] = s.name, s.id
	}
	folders := scratch.New(stateRoot)
	folders.BindNames(names)
	metaRoots := map[string]string{}
	for _, s := range cases {
		testdbseed.InsertSession(t, database, s.id, "proj-rec")
		dirs, err := folders.Ensure(s.name)
		testutil.FailErr(t, "ensure dirs "+s.id, err)
		s.dirs, metaRoots[s.id] = dirs, dirs.ExportMeta
		s.interrupt(t)
		if s.askMode {
			_, err := database.ExecContext(ctx, `UPDATE sessions SET mode = 'ask' WHERE id = ?`, s.id)
			testutil.FailErr(t, "move to Ask mode", err)
		}
	}
	testdbseed.InsertSession(t, database, "sess-idle", "proj-rec")
	idle, err := folders.Ensure("idle")
	testutil.FailErr(t, "ensure idle dirs", err)
	testutil.FailErr(t, "write idle file", os.WriteFile(filepath.Join(idle.Scratch, "other.txt"), []byte("untouched"), 0o600))

	toolProfiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	executor := toolexecution.NewExecutor(toolprofiles.NewProfilePolicyEngine(sandbox.NewBoundary(sandbox.Config{}, toolProfiles)), tools.NewDefaultRegistry(), toolprofiles.DefaultToolProfileID)
	guards := &turnguards.Service{ToolPolicy: &policyfacts.Service{}, Feedback: &policyfeedback.Service{}, Workspace: noWorkspace{}}
	guards.SetToolMetadata(executor.Metadata)

	outcomes := scratchexport.FileOutcomes{MetaRoot: func(_ context.Context, sessionID string) (string, error) {
		return metaRoots[sessionID], nil
	}}
	exports := scratchexport.NewService(scratchexport.NewSessionQuota(1024), outcomes)
	execMgr := &execution.Lifetime{}
	execMgr.SetScratch(folders)
	toolContext := toolcontext.New(nil, nil, nil, nil, nil, nil, execMgr)
	toolContext.SetScratchExport(exports)
	registry := bootrecovery.New()
	b := &serveBuilder{
		startup: startupBootstrap{ctx: ctx, recovery: registry},
		storage: persistence.Runtime{Database: database, Directory: stateRoot, Sessions: sessionstore.NewSQL(database)},
		sessions: &sessions.Runtime{Manager: &session.Host{
			Coordinator: &coordinatorcontrol.Service{Guards: guards},
			Runner:      &turnexecution.Service{Execution: execMgr},
			ToolContext: toolContext,
		}},
	}
	testutil.FailErr(t, "wireWaitRecovery", b.wireWaitRecovery(nil, &awaitstore.Store{DB: database}))

	firstBoot := map[string]scratchexport.ExportOutcome{}
	for boot := range 2 {
		report, err := registry.Run(ctx, bootrecovery.PhaseServe)
		testutil.FailErr(t, "run boot recovery", err)
		if degraded := report.Degraded(); len(degraded) != 0 {
			t.Fatalf("boot %d degraded: %+v", boot+1, degraded)
		}
		for _, s := range cases {
			outcome, found, err := outcomes.LookupExportOutcome(ctx, s.id, "call-"+s.id)
			testutil.FailErr(t, "look up outcome", err)
			if !found || outcome.ErrorCode != s.want.String() || outcome.Succeeded != (s.want == policycode.Code{}) {
				t.Fatalf("boot %d %s: outcome found=%t %+v, want code %q", boot+1, s.id, found, outcome, s.want.String())
			}
			content, readErr := os.ReadFile(filepath.Join(s.dirs.Scratch, "interrupted.txt"))
			if (readErr == nil) != outcome.Succeeded || outcome.Succeeded && string(content) != interruptedPayload {
				t.Fatalf("boot %d %s: file %q, %v with outcome %+v", boot+1, s.id, content, readErr, outcome)
			}
			if outcome.Succeeded {
				custody, err := exports.Inspect(s.dirs.ExportMeta, s.dirs.Scratch, s.id, "interrupted.txt", true)
				testutil.FailErr(t, "inspect finished export", err)
				if !custody.Found || custody.PendingIntent || !custody.ExternalUntrusted {
					t.Fatalf("boot %d %s: custody %+v", boot+1, s.id, custody)
				}
			}
			room, err := exports.Publisher.Quota.Available(ctx, s.dirs.Scratch)
			testutil.FailErr(t, "measure room", err)
			if used := 1024 - room; used != int64(len(content)) {
				t.Fatalf("boot %d %s: %d bytes are used, the file has %d", boot+1, s.id, used, len(content))
			}
			if boot == 0 {
				firstBoot[s.id] = outcome
			} else if !reflect.DeepEqual(outcome, firstBoot[s.id]) {
				t.Fatalf("%s outcome changed across boots:\nfirst:  %+v\nsecond: %+v", s.id, firstBoot[s.id], outcome)
			}
		}
		if got, err := os.ReadFile(filepath.Join(idle.Scratch, "other.txt")); err != nil || strings.TrimSpace(string(got)) != "untouched" {
			t.Fatalf("boot %d changed an idle session: %q, %v", boot+1, got, err)
		}
	}
}
