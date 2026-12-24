package promptloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/pkg/api"
)

type visualFixture struct {
	loop    *PromptLoop
	store   visual.Store
	session *api.Session
	covers  []string
	// stored are the messages the transcript holds.
	stored []api.Message
}

func newVisualFixture(t *testing.T, maxBytes int, coverErr error) *visualFixture {
	t.Helper()
	f := &visualFixture{store: visual.NewMemoryStore(), session: &api.Session{ID: "root-1", ProjectID: "proj-1"}}
	f.loop, _ = newFramingBoundaryPromptLoop(t, maxBytes)
	f.loop.Tools.Context.Deps.RootSessionID = func(context.Context, string) string { return f.session.ID }
	f.loop.Tools.Deps.VisualStore = f.store
	f.loop.Tools.Deps.DesignateProjectCover = func(_ context.Context, projectID, rootSessionID, artifactID string) error {
		f.covers = append(f.covers, projectID+"/"+rootSessionID+"/"+artifactID)
		return coverErr
	}
	f.loop.Projection.Deps.AppendMessages = func(_ context.Context, _ string, msgs ...api.Message) error {
		if len(f.covers) != 0 {
			return fmt.Errorf("the cover was set before the result was stored: %v", f.covers)
		}
		f.stored = append(f.stored, msgs...)
		return nil
	}
	return f
}

// capturedPage is what every tool of visualFixture returns or quotes.
const capturedPage = `{"mime":"image/png","text":"text of the page"}`

func pngCapture() *tools.VisualCapture {
	return &tools.VisualCapture{
		Bytes: visual.TestPNG1x1Bytes(), Mime: "image/png", Source: api.VisualArtifactSourceCapture,
		Caption: "board", Perceive: true, Projected: true,
	}
}

// storeOfTheTurn refuses writes of an ended turn, as the durable store does.
type storeOfTheTurn struct{ visual.Store }

func (s storeOfTheTurn) Put(ctx context.Context, root string, entry visual.Entry) (api.VisualArtifact, error) {
	if err := ctx.Err(); err != nil {
		return api.VisualArtifact{}, err
	}
	return s.Store.Put(ctx, root, entry)
}

// endings are the ways a call that took a picture can end.
var endings = map[string]struct {
	outcome api.ToolResultOutcome
	finish  func() (string, error)
}{
	"accepted":  {api.ToolResultOutcomeCompleted, func() (string, error) { return capturedPage, nil }},
	"failed":    {api.ToolResultOutcomeError, func() (string, error) { return "", errors.New("the page closed: " + capturedPage) }},
	"refused":   {api.ToolResultOutcomeRejected, func() (string, error) { return "", refusedStep() }},
	"too large": {api.ToolResultOutcomeRejected, func() (string, error) { return tooLargePage(), nil }},
	"refused before its effect": {api.ToolResultOutcomeRejected, func() (string, error) {
		return "", refusedStep().WithCause(&toolrejection.ToolReject{Code: policycode.CaptureActionFailed, BeforeEffect: true})
	}},
}

func refusedStep() *guidance.Refusal {
	return guidance.NewRefusal(policycode.CaptureActionFailed, "The step failed at "+capturedPage)
}

func tooLargePage() string {
	return strings.TrimSuffix(capturedPage, "}") + `,"rest":"` + strings.Repeat("x", capPropertySpillBytes) + `"}`
}

// call runs one call of tool from its start to its stored message. stop ends
// the turn while the tool still runs.
func (f *visualFixture) call(t *testing.T, tool string, finish func() (string, error), stop bool) (singleToolOutcome, []api.Message) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reg := toolstest.NewRegistry()
	testutil.FailErr(t, "register tool", reg.Register(tool, func(_ context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		tc.Effects.Out.Visual = pngCapture()
		tc.Effects.Out.DisplaySubject = "npm run dev"
		tc.Effects.Out.Process = &api.ToolProcessHandle{Handle: "process-1", Running: true}
		if stop {
			cancel()
		}
		return finish()
	}))
	f.loop.Tools.Context.Deps.Tools = reg
	call := api.ToolCall{ID: "call-1", Name: tool, Args: map[string]any{}}
	out := f.loop.Batch.executeOneToolCall(ctx, f.session, f.session.ID, "", nil, call,
		tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: f.session.ID, Agent: "coordinator"}}, nil, "assistant", api.CoordinatorRunContext{}, false)
	last := time.Time{}
	history, err := f.loop.Batch.persistClassifiedToolOutcome(ctx, f.session.ID, f.session, nil,
		toolCallOutcome{toolName: tool, toolArgs: call.Args, toolMsg: out.toolMsg, outputBanner: out.outputBanner}, &last, &promptLoopTurnState{})
	testutil.FailErr(t, "store the result", err)
	if len(history) != 1 || len(f.stored) != 1 || f.stored[0].ToolResult == nil {
		t.Fatalf("history = %+v, stored = %+v", history, f.stored)
	}
	return out, history
}

func (f *visualFixture) storedPictures(t *testing.T) []string {
	t.Helper()
	stored, err := f.store.ListTree(t.Context(), f.session.ID)
	testutil.FailErr(t, "list pictures", err)
	ids := make([]string, 0, len(stored))
	for _, item := range stored {
		ids = append(ids, item.ID)
	}
	return ids
}

// However a call ends, its result carries what the host knows about it. The
// content rule reads what the call returned first, and what it withholds is
// neither stored nor shown.
func TestEverySettledCallKeepsWhatItLeftUnlessARuleWithholdsIt(t *testing.T) {
	for name, ending := range endings {
		for _, withheld := range []bool{false, true} {
			for _, stop := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/withheld=%t/stopped=%t", name, withheld, stop), func(t *testing.T) {
					f := newVisualFixture(t, capPropertyResultBytes, nil)
					f.loop.Tools.Deps.VisualStore = storeOfTheTurn{f.store}
					var read []string
					f.loop.Batch.Closeout.Deps.EvaluateContentAnchor = func(_ context.Context, _ *api.Session, _ string, seen oar.ContentObservation, _ string, _ map[string]any) (*guidance.Refusal, bool) {
						read = append(read, seen.Segments[0].Content)
						return guidance.NewRefusal(policycode.ToolArgsInvalid, "Withheld"), withheld
					}

					_, history := f.call(t, toolcontract.ToolCapturePage, ending.finish, stop)

					returned, err := ending.finish()
					if err != nil {
						returned = err.Error()
					}
					if len(read) != 1 || read[0] != returned {
						t.Fatalf("the rule read %d results, want what the call returned, whole", len(read))
					}
					msg, result, stored := f.stored[0], f.stored[0].ToolResult, f.storedPictures(t)
					if withheld {
						encoded, err := json.Marshal([]api.Message{msg, history[0]})
						testutil.FailErr(t, "encode result", err)
						if len(stored) != 0 || result.Visual != nil || result.Outcome != api.ToolResultOutcomeRejected ||
							strings.Contains(string(encoded), "text of the page") || strings.Contains(string(encoded), "npm run dev") {
							t.Fatalf("withheld content came out: pictures=%v result=%s", stored, encoded)
						}
						return
					}
					if result.Outcome != ending.outcome {
						t.Fatalf("outcome = %q, want %q", result.Outcome, ending.outcome)
					}
					if len(stored) != 1 || result.Visual == nil || result.Visual.ID != stored[0] || !result.Visual.Perceive ||
						msg.Content != result.Content || !strings.Contains(msg.Content, stored[0]) {
						t.Fatalf("result does not carry its picture %v: %+v content=%.200q", stored, result.Visual, msg.Content)
					}
					if result.Process == nil || result.Process.Handle != "process-1" || result.DisplaySubject != "npm run dev" {
						t.Fatalf("result lost what the call left: process=%+v subject=%q", result.Process, result.DisplaySubject)
					}
				})
			}
		}
	}
}

// Only a stored result of a call that did what was asked sets the cover.
func TestTheCoverIsThePictureOfAStoredSuccessfulCapture(t *testing.T) {
	for _, tool := range []string{toolcontract.ToolCapturePage, toolcontract.ToolRenderView, toolcontract.ToolMeasurePage} {
		for name, ending := range endings {
			t.Run(tool+"/"+name, func(t *testing.T) {
				f := newVisualFixture(t, capPropertyResultBytes, errors.New("a cover that cannot be set does not fail the call"))
				f.call(t, tool, ending.finish, false)
				var want []string
				if ending.outcome == api.ToolResultOutcomeCompleted && tool != toolcontract.ToolMeasurePage {
					want = []string{"proj-1/root-1/" + f.storedPictures(t)[0]}
				}
				if !slices.Equal(f.covers, want) {
					t.Fatalf("covers = %v, want %v", f.covers, want)
				}
			})
		}
	}
}

// A call the host could not record leaves no picture and no cover behind.
func TestAnUnrecordedCallLeavesNoPicture(t *testing.T) {
	for name, ending := range endings {
		t.Run(name, func(t *testing.T) {
			f := newVisualFixture(t, capPropertyResultBytes, nil)
			f.loop.Tools.Deps.Invocations = &refusingRecorder{}
			out, _ := f.call(t, toolcontract.ToolCapturePage, ending.finish, false)
			if out.endTurn == nil {
				t.Fatal("a refused settlement did not end the turn")
			}
			if stored := f.storedPictures(t); len(stored) != 0 || len(f.covers) != 0 || f.stored[0].ToolResult.Visual != nil {
				t.Fatalf("pictures=%v covers=%v result=%+v", stored, f.covers, f.stored[0].ToolResult.Visual)
			}
		})
	}
}

// The artifact ID leads JSON, so compaction keeps it.
func TestArtifactIDLeadsTheResult(t *testing.T) {
	f := newVisualFixture(t, capPropertyResultBytes, nil)
	f.call(t, toolcontract.ToolCapturePage, endings["accepted"].finish, false)
	if !strings.HasPrefix(f.stored[0].Content, `{"artifact_id":"`+f.storedPictures(t)[0]+`"`) {
		t.Fatalf("content = %s", f.stored[0].Content)
	}
}
