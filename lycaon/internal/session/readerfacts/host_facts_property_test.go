package readerfacts_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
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
		facts, err := resolver.HostFacts(t.Context(), sess, "")
		testutil.FailErr(t, "HostFacts", err)
		if transcript.reads != before {
			t.Fatalf("trial %d (sess=%q child=%v): HostFacts triggered %d state transcript reads, want 0",
				trial, sessID, sess.IsWorkerChild(), transcript.reads-before)
		}
		if got := facts.RecordsDatabase != ""; got != sess.IsWorkerChild() {
			t.Fatalf("trial %d (sess=%q child=%v): names the session records %v; a worker's instructions are written before its databases open",
				trial, sessID, sess.IsWorkerChild(), got)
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
