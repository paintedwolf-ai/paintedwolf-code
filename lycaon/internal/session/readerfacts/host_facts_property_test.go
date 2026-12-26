package readerfacts_test

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	sessioncatalog "github.com/lycaon/lycaon/internal/session/catalog"
	"github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/session/promptsource"
	"github.com/lycaon/lycaon/internal/session/readerfacts"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type countingStateTranscript struct {
	reads int
}

func (c *countingStateTranscript) GetMessages(context.Context, string) ([]api.Message, error) {
	c.reads++
	return nil, nil
}

type stubFrameSource struct {
	bySession map[string][]string
}

func (s stubFrameSource) BuildCoordinatorTurnFrame(_ context.Context, sessionID string, _ *api.Session) (inject.CoordinatorTurnFrame, error) {
	return inject.CoordinatorTurnFrame{
		RunContext: api.CoordinatorRunContext{
			AllowedAgents: append([]string(nil), s.bySession[sessionID]...),
		},
	}, nil
}

// TestHostFactsTakesZeroStateReadings verifies I8: HostFacts resolves host
// facts for every generated session without taking a session-state reading.
func TestHostFactsTakesZeroStateReadings(t *testing.T) {
	rng := rand.New(rand.NewPCG(11, 20261206))
	rootDir := t.TempDir()
	dataDir := t.TempDir()

	transcript := &countingStateTranscript{}
	workerState := workeroutcomes.NewState(workeroutcomes.StatePorts{
		TranscriptStore: transcript,
	})
	frames := stubFrameSource{bySession: map[string][]string{}}
	ctxSrc := &promptsource.Context{
		Frame:       frames,
		WorkerState: workerState,
	}

	rosters := [][]string{
		nil,
		{"implementer"},
		{"implementer", "skeptic"},
		{"code-explorer", "web-researcher"},
	}
	modes := []api.SessionMode{api.SessionModeAgent, api.SessionModeAsk}
	postures := []api.SessionPosture{api.SessionPostureBuild, api.SessionPostureVet}

	for trial := 0; trial < 48; trial++ {
		wsPath := ""
		if rng.IntN(3) != 0 {
			wsPath = rootDir
		}
		catalog := &sessioncatalog.Service{}
		workspace := sessionscope.New(nil)
		workspace.DataDir = dataDir
		prof := profiles.New(nil, catalog, workspace)
		workspaces := workerworkspace.New(nil, workspace, nil)
		tctx := toolcontext.New(nil, nil, workspace, nil, prof, nil, nil)
		resolver := readerfacts.New(readerfacts.Sources{
			Catalog:     catalog,
			Profiles:    prof,
			Workspace:   workspace,
			Workspaces:  workspaces,
			ToolContext: tctx,
		})
		webSearch := rng.IntN(2) == 1
		resolver.Bind(func() bool { return webSearch }, ctxSrc.AllowedAgents)

		sessID := fmt.Sprintf("sess-%d", trial)
		if rng.IntN(6) == 0 {
			sessID = ""
		}
		parentID := ""
		if rng.IntN(3) == 0 {
			parentID = "parent-1"
		}
		declared := rosters[rng.IntN(len(rosters))]
		if sessID != "" {
			frames.bySession[sessID] = declared
		}

		sess := &api.Session{
			ID:              sessID,
			ParentSessionID: parentID,
			ProjectID:       "proj-1",
			WorkspacePath:   wsPath,
			Mode:            modes[rng.IntN(len(modes))],
			Posture:         postures[rng.IntN(len(postures))],
		}

		before := transcript.reads
		facts, err := resolver.HostFacts(t.Context(), sess)
		testutil.FailErr(t, "HostFacts", err)
		if transcript.reads != before {
			t.Fatalf("trial %d (sess=%q child=%v): HostFacts triggered %d state transcript reads, want 0",
				trial, sessID, sess.IsWorkerChild(), transcript.reads-before)
		}
		if !sess.IsWorkerChild() {
			want := declared
			if sessID == "" || len(want) == 0 {
				want = spawn.AmbientAllowedAgents()
			}
			if !slices.Equal(facts.SpawnAllowlist, want) {
				t.Fatalf("trial %d: SpawnAllowlist = %v, want %v", trial, facts.SpawnAllowlist, want)
			}
		}
	}
}

type stubWorkerLedger struct {
	byParent map[string][]api.WorkerTask
}

func (s *stubWorkerLedger) ListBySession(_ context.Context, _, sessionID string, _ ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return s.byParent[sessionID], nil
}

func TestHostFactsTopologyMatchesRecordAccessBeforeAndAfterFirstWorker(t *testing.T) {
	ctx := t.Context()
	catalog := &sessioncatalog.Service{}
	workspace := sessionscope.New(nil)
	workspace.DataDir = t.TempDir()
	prof := profiles.New(nil, catalog, workspace)
	workspaces := workerworkspace.New(nil, workspace, nil)
	tctxSvc := toolcontext.New(nil, nil, workspace, nil, prof, nil, nil)
	ledger := &stubWorkerLedger{byParent: map[string][]api.WorkerTask{}}
	tctxSvc.SetWorkers(ledger)

	resolver := readerfacts.New(readerfacts.Sources{
		Catalog:     catalog,
		Profiles:    prof,
		Workspace:   workspace,
		Workspaces:  workspaces,
		ToolContext: tctxSvc,
	})
	resolver.Bind(func() bool { return false }, func(context.Context, *api.Session) ([]string, error) {
		return []string{"implementer"}, nil
	})

	sess := &api.Session{
		ID:            "sess-coord",
		ProjectID:     "proj-1",
		WorkspacePath: t.TempDir(),
		Mode:          api.SessionModeAgent,
		Posture:       api.SessionPostureBuild,
	}
	denied := map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true}

	check := func(stage string, wantWorkersReadable bool) {
		t.Helper()
		obs, err := resolver.Observe(ctx, sess)
		testutil.FailErr(t, stage+" Observe", err)
		obs.DeniedRecordKinds = denied
		facts, err := readerfacts.Derive(obs)
		testutil.FailErr(t, stage+" Derive", err)

		execTop, err := tctxSvc.RecordTopology(ctx, sess, obs.Roots)
		testutil.FailErr(t, stage+" RecordTopology", err)
		if !maps.Equal(facts.RecordTopology.ChildWorkerSessions, execTop.ChildWorkerSessions) {
			t.Fatalf("%s: prompt topology %+v != execution topology %+v", stage, facts.RecordTopology.ChildWorkerSessions, execTop.ChildWorkerSessions)
		}

		allowedKinds := recordrelations.AllKinds()
		delete(allowedKinds, recordrelations.CoordinationKind)
		sqlReach := recordrelations.Reach{Kinds: allowedKinds, Topology: execTop}
		sqlCanRead := sqlReach.CanRead(recordrelations.Workers)
		if sqlCanRead != wantWorkersReadable {
			t.Fatalf("%s: SQL CanRead(workers) = %v, want %v", stage, sqlCanRead, wantWorkersReadable)
		}

		reader, err := prompts.NewReader(facts, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID,
			Offered:   []string{"command"},
			Declared:  true,
		})
		testutil.FailErr(t, stage+" NewReader", err)
		promptCanOrient, _ := reader.Facts()["can_orient"].(bool)
		if promptCanOrient != sqlCanRead || reader.CanReadRecordRelation(recordrelations.Workers) != sqlCanRead {
			t.Fatalf("%s: prompt can_orient=%v reads_workers=%v != SQL CanRead(workers)=%v",
				stage, promptCanOrient, reader.CanReadRecordRelation(recordrelations.Workers), sqlCanRead)
		}
	}

	// Before the first worker: coordination is denied and the coordinator has no workers.
	check("before-first-worker", false)

	// After the first worker: both prompt and SQL see the child worker and allow reading workers.
	ledger.byParent[sess.ID] = []api.WorkerTask{{
		ID:              "job-1",
		WorkerRecordID:  "w-1",
		ParentSessionID: sess.ID,
		ChildSessionID:  "sess-w1",
	}}
	check("after-first-worker", true)

	// RecordTopology errors propagate from Observe.
	errLedger := &errWorkerLedger{err: fmt.Errorf("ledger unavailable")}
	errSvc := toolcontext.NewService(toolcontext.ServiceConfig{Workers: errLedger})
	errResolver := readerfacts.NewResolver(readerfacts.ResolverConfig{
		ProfileRegistry: profiles.DefaultRegistry(),
		ToolContext:     errSvc,
	})
	if _, err := errResolver.Observe(ctx, sess); err == nil {
		t.Fatal("Observe succeeded when RecordTopology returned an error")
	}
}

type errWorkerLedger struct{ err error }

func (e *errWorkerLedger) ListByParentSession(context.Context, string) ([]api.WorkerTask, error) {
	return nil, e.err
}
