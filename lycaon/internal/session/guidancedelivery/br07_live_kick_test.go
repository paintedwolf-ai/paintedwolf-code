package guidancedelivery

import (
	"context"
	"maps"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type capturingKickEngine struct {
	inner    prompts.PromptTemplateEngine
	captured []map[string]any
}

func (c *capturingKickEngine) Render(ctx context.Context, template string, data map[string]any) (string, error) {
	return c.inner.Render(ctx, template, data)
}

func (c *capturingKickEngine) RenderInject(ctx context.Context, ref string, data map[string]any) (string, error) {
	return c.inner.RenderInject(ctx, ref, data)
}

func (c *capturingKickEngine) RenderGuidance(ctx context.Context, ref string, data map[string]any) (string, error) {
	return c.inner.RenderGuidance(ctx, ref, data)
}

func (c *capturingKickEngine) RenderKick(ctx context.Context, reader prompts.Reader, name string, data map[string]any) (string, error) {
	c.captured = append(c.captured, maps.Clone(data))
	return c.inner.RenderKick(ctx, reader, name, data)
}

func (c *capturingKickEngine) Register(name string, template string) error {
	return c.inner.Register(name, template)
}

type br07StubSessions struct{ sess *api.Session }

func (s br07StubSessions) Get(_ context.Context, _ string) (*api.Session, error) { return s.sess, nil }

type br07StubTranscriptStore struct{}

func (br07StubTranscriptStore) GetMessage(context.Context, string, string) (api.Message, error) {
	return api.Message{}, nil
}
func (br07StubTranscriptStore) GetMessages(context.Context, string) ([]api.Message, error) {
	return nil, nil
}

type mutableCycleState struct{ state surface.ImplementSessionState }

func (m *mutableCycleState) ForSession(context.Context, *api.Session) surface.ImplementSessionState {
	return m.state
}

type mutableDecisions struct{ pending bool }

func (m *mutableDecisions) GetByJob(context.Context, string) (api.WorkerDecisionRequest, bool, error) {
	if !m.pending {
		return api.WorkerDecisionRequest{}, false, nil
	}
	return api.WorkerDecisionRequest{Question: "Proceed?"}, true, nil
}

func br07ConfigRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
}

func br07CoordinatorReader(t *testing.T) prompts.Reader {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Offered:   []string{"promote_overlay", "instruct_worker", "update_progress", "wait"},
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader", err)
	return reader
}

// TestBR07InvariantI7LiveKickStagingAndRender proves systemic invariant I7:
// across every combination of disposition x acknowledged x decision_pending x
// siblings (0, 1) x results_pending (0, 1), mutating state between scheduling
// and delivery stages the kick iff CompletionOwed is true at delivery, and
// every rendered variable equals the state at delivery, not at scheduling.
func TestBR07InvariantI7LiveKickStagingAndRender(t *testing.T) {
	const sessionID = "coord-session"
	const jobID = "job-worker-1"

	reader := br07CoordinatorReader(t)
	baseEngine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: br07ConfigRoot(t)})
	dispositions := []string{"pending", "landed", "rejected", "shelved", "none"}

	for _, disp := range dispositions {
		for _, ack := range []bool{false, true} {
			for _, dec := range []bool{false, true} {
				for _, siblings := range []int{0, 1} {
					for _, resultsPending := range []int{0, 1} {
						liveDisp := "pending"
						liveAck := false
						liveChanged := []string{"stale/at-schedule.go"}
						decisions := &mutableDecisions{pending: false}
						cycleState := &mutableCycleState{state: surface.ImplementSessionState{
							WorkersInFlight:   9,
							PendingOverlayIDs: []string{"stale-1", "stale-2"},
						}}

						results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{
							Digests:   workeroutcomes.NewDigests(),
							Decisions: decisions,
						})
						results.SetResultNotices(func(_ context.Context, askedJob string) (map[string]any, bool, error) {
							if askedJob != jobID {
								return nil, false, nil
							}
							return map[string]any{
								"worker":        "builder",
								"leg_status":    "complete",
								"result_handle": "result-1",
								"disposition":   liveDisp,
								"acknowledged":  liveAck,
								"changed":       liveChanged,
								"not_applied":   []string(nil),
							}, true, nil
						})

						capture := &capturingKickEngine{inner: baseEngine}
						kicks := &kick.KickEngine{}
						kicks.SetPromptEngine(capture)
						var signals recordedSignals
						svc := New(
							br07StubSessions{sess: &api.Session{ID: sessionID, ProjectID: "proj-1"}},
							br07StubTranscriptStore{},
							&signals,
							cycleState,
							results,
							nil,
						)
						svc.SetRequestReader(func(context.Context, *api.Session, []api.Message) (prompts.Reader, error) {
							return reader, nil
						})
						svc.Bind(kicks, anchor.NewBus(kicks))
						testutil.FailErr(t, "install anchor registry", svc.InstallAnchorRegistry())

						// Schedule the kick at completion time (carrying job identity, not frozen facts).
						env := results.EnvelopeForTerminal(t.Context(), sessionID, jobID)
						svc.Emit(t.Context(), sessionID, anchor.WorkerTaskFinished, env)

						// Mutate live state between scheduling and delivery.
						liveDisp = disp
						liveAck = ack
						decisions.pending = dec
						if disp == "none" {
							liveChanged = nil
						} else {
							liveChanged = []string{"live/at-delivery.go"}
						}
						var pendingIDs []string
						if resultsPending == 1 {
							pendingIDs = []string{"ov-1"}
						}
						cycleState.state = surface.ImplementSessionState{
							WorkersInFlight:   siblings,
							PendingOverlayIDs: pendingIDs,
						}

						testutil.FailErr(t, "DeliverPending", svc.DeliverPending(t.Context(), sessionID))

						wantOwed, _ := results.CompletionOwed(t.Context(), sessionID, jobID)
						expectedOwed := !(ack && disp != "pending" && !dec)
						if wantOwed != expectedOwed {
							t.Fatalf("disp=%s ack=%v dec=%v: CompletionOwed=%v want %v", disp, ack, dec, wantOwed, expectedOwed)
						}

						if !wantOwed {
							if len(signals) != 0 || len(capture.captured) != 0 {
								t.Fatalf("disp=%s ack=%v dec=%v sib=%d pend=%d: expected suppressed kick, got signals=%v renders=%d",
									disp, ack, dec, siblings, resultsPending, signals, len(capture.captured))
							}
							continue
						}

						if len(signals) != 1 || len(capture.captured) != 1 {
							t.Fatalf("disp=%s ack=%v dec=%v sib=%d pend=%d: expected 1 delivered kick, got signals=%v renders=%d",
								disp, ack, dec, siblings, resultsPending, signals, len(capture.captured))
						}
						vars := capture.captured[0]
						if got := vars["siblings_in_flight"]; got != siblings {
							t.Fatalf("disp=%s ack=%v dec=%v sib=%d pend=%d: siblings_in_flight=%v want %d",
								disp, ack, dec, siblings, resultsPending, got, siblings)
						}
						if got := vars["results_pending"]; got != resultsPending {
							t.Fatalf("disp=%s ack=%v dec=%v sib=%d pend=%d: results_pending=%v want %d",
								disp, ack, dec, siblings, resultsPending, got, resultsPending)
						}
						wr, _ := vars["worker_result"].(map[string]any)
						if wr == nil {
							t.Fatalf("disp=%s ack=%v dec=%v: missing live worker_result", disp, ack, dec)
						}
						if wr["disposition"] != disp {
							t.Fatalf("worker_result.disposition=%v want %q", wr["disposition"], disp)
						}
						if wr["acknowledged"] != ack {
							t.Fatalf("worker_result.acknowledged=%v want %v", wr["acknowledged"], ack)
						}
						if !reflect.DeepEqual(wr["changed"], liveChanged) {
							t.Fatalf("worker_result.changed=%v want %v (must reflect delivery state, not scheduling)", wr["changed"], liveChanged)
						}
					}
				}
			}
		}
	}
}
