//go:build integration

package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOverCapTurnMarksTheCheckpointTruncated(t *testing.T) {
	mgr, sessionID, dir, repositories := newCheckpointTestSession(t)
	ctx := context.Background()
	testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(dir, "src"), 0o755))

	_, err := mgr.Submissions.Prompt(ctx, sessionID, "touch everything")
	testutil.FailErr(t, "prompt", err)
	anchor := visibleUserMessageIDs(t, mgr, sessionID)[0]

	for i := 0; i < sessioncheckpoint.MaxPaths+20; i++ {
		rel := "src/f" + strconv.Itoa(i) + ".go"
		testutil.FailErr(t, "seed "+rel,
			os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), []byte("before"), 0o644))
		mgr.Chats.Captures.RecordPrimaryMutation(ctx, sessionID, "", rel)
	}

	man, err := sessioncheckpoint.New(mgr.Workspace.DataDir, dir, repositories.Checkpoints).Load(t.Context(), sessionID, anchor)
	testutil.FailErr(t, "load manifest", err)
	if len(man.Paths) != sessioncheckpoint.MaxPaths {
		t.Fatalf("captured %d paths, want the cap %d", len(man.Paths), sessioncheckpoint.MaxPaths)
	}
	if !man.Truncated {
		t.Fatal("an over-cap turn must leave a checkpoint that reports itself truncated")
	}
}

func TestManagerPostureOverlayIntegration(t *testing.T) {
	reg, err := profiles.LoadPostureRegistry()
	testutil.FailErr(t, "profiles.LoadPostureRegistry failed", err)
	dir := t.TempDir()
	overlayDir := filepath.Join(dir, settingsoverlay.DirName())
	if err := os.MkdirAll(overlayDir, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	overlay := []byte(`
postures:
  vet:
    label: Audit
`)
	if err := os.WriteFile(filepath.Join(overlayDir, "postures.yaml"), overlay, 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}

	persistence := storetest.New(t)
	mgr := NewHost(persistence, Models{Client: llm.NewMockProvider(testMockConfig(t)), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	mgr.Profiles.SetPostureRegistry(reg)

	// Project postures require project settings trust.
	projectID := RegisterProjectContextForTest(t, mgr, persistence.DB(), dir)
	sess := &api.Session{ID: "overlay", ProjectID: projectID, Posture: api.SessionPostureVet, WorkspacePath: dir}

	effective, err := mgr.Profiles.EffectivePostures(t.Context(), sess)
	testutil.FailErr(t, "mgr.Profiles.EffectivePostures failed", err)
	spec, err := effective.Get(api.SessionPostureVet)
	testutil.FailErr(t, "effective.Get failed", err)
	if spec.Label != "Audit" {
		t.Fatalf("effective label = %q", spec.Label)
	}
}

func TestPostureOverlayRejectsUnknownPosture(t *testing.T) {
	reg, err := profiles.LoadPostureRegistry()
	testutil.FailErr(t, "profiles.LoadPostureRegistry failed", err)
	dir := t.TempDir()
	overlayDir := filepath.Join(dir, settingsoverlay.DirName())
	if err := os.MkdirAll(overlayDir, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	if err := os.WriteFile(filepath.Join(overlayDir, "postures.yaml"), []byte(`
postures:
  plan:
    label: Plan
`), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	persistence := storetest.New(t)
	mgr := NewHost(persistence, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.Profiles.SetPostureRegistry(reg)
	projectID := RegisterProjectContextForTest(t, mgr, persistence.DB(), dir)
	sess := &api.Session{ID: "overlay", ProjectID: projectID, Posture: api.SessionPostureVet, WorkspacePath: dir}
	if _, err := mgr.Profiles.EffectivePostures(t.Context(), sess); err == nil {
		t.Fatal("expected unknown overlay posture error")
	}
}

type feedbackReadFailureStore struct {
	sessionstore.TranscriptRepository
	failRead bool
}

func (s *feedbackReadFailureStore) GetMessage(ctx context.Context, sessionID, messageID string) (api.Message, error) {
	if s.failRead {
		s.failRead = false
		return api.Message{}, errors.New("injected feedback read failure")
	}
	return s.TranscriptRepository.GetMessage(ctx, sessionID, messageID)
}

func TestPolicyFeedbackRetriesRenderingAndPersistenceWithoutLoss(t *testing.T) {
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	storage := &feedbackReadFailureStore{TranscriptRepository: sessionStore.Transcript}
	sessionStore.Transcript = storage
	mgr := NewHost(sessionStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	decision := &oar.Decision{Effect: oarcore.EffectNudge, Code: policycode.ToolArgsInvalid, Rule: "example/TOOL_ARGS_INVALID", Copy: map[string]string{"what": "frozen observation"}}
	testutil.FailErr(t, "queue before renderer", mgr.Coordinator.Guidance.DeliverAdvisories(t.Context(), sess.ID, oar.AnchorCoordinatorPostTurn, decision))
	lease := mgr.Coordinator.Runtime.Kicks().LeasePolicyFeedback(sess.ID)
	if _, err := mgr.Coordinator.Guidance.TakePolicy(t.Context(), sess.ID); err == nil {
		t.Fatal("missing renderer accepted")
	}
	mgr.SetOARPipeline(nil, advisoryTestManager(t).Coordinator.Feedback.Renderer())
	storage.failRead = true
	if _, err := mgr.Coordinator.Guidance.TakePolicy(t.Context(), sess.ID); err == nil {
		t.Fatal("injected read failure not returned")
	}
	retry := mgr.Coordinator.Runtime.Kicks().LeasePolicyFeedback(sess.ID)
	if retry.ID != lease.ID || len(retry.Entries) != 1 {
		t.Fatal("failure lost or replaced staged feedback")
	}
	messages, err := mgr.Coordinator.Guidance.TakePolicy(t.Context(), sess.ID)
	testutil.FailErr(t, "retry persisted feedback", err)
	stored, err := sessionStore.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read transcript", err)
	if len(messages) != 1 || len(stored) != 1 || messages[0].ID != lease.ID {
		t.Fatalf("retry duplicated feedback: returned=%d stored=%d", len(messages), len(stored))
	}
}

func TestPolicyAdvisoryRoutingAtEveryHostBoundary(t *testing.T) {
	anchors := []string{oar.AnchorToolPreInvoke, oar.AnchorCoordinatorPreInvoke, oar.AnchorSessionPreInvoke, oar.AnchorToolHandler, oar.AnchorToolRejected, oar.AnchorCoordinatorPostTurn, oar.AnchorCoordinatorCloseoutCheck, oar.AnchorWorkerReportCheck, oar.AnchorWorkerFinalize, oar.AnchorToolPost, oar.AnchorCredentialAssignment, oar.AnchorReferencePublication, oar.AnchorContentInput, oar.AnchorContentOutput, oar.AnchorContentToolResult}
	for _, anchor := range anchors {
		for _, effect := range []oarcore.Effect{oarcore.EffectWarn, oarcore.EffectNudge} {
			t.Run(anchor+"/"+string(effect), func(t *testing.T) {
				mgr := advisoryTestManager(t)
				rule := &oar.Rule{SpecVersion: "1.0", ID: policycode.ToolArgsInvalid.String(), Kind: oar.KindPolicy, Anchor: anchor, Effect: effect, Enforcement: "enforce", OnError: "fail_closed", Copy: oar.Copy{What: "Frozen boundary observation"}}
				pipeline := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{rule}), nil, oar.NewCounterStore())
				pipeline.EnableAnchor(anchor)
				mgr.SetOARPipeline(pipeline, mgr.Coordinator.Feedback.Renderer())
				gc := oar.NewGuardContext()
				gc.Session.SessionID = "session"
				res, err := pipeline.EvaluateBlock(t.Context(), anchor, gc)
				testutil.FailErr(t, "evaluate boundary", err)
				if res.Decision == nil || res.Decision.Effect != effect {
					t.Fatalf("decision = %#v", res.Decision)
				}
				inline := anchor == oar.AnchorWorkerFinalize || effect == oarcore.EffectWarn && (anchor == oar.AnchorToolPost || anchor == oar.AnchorCredentialAssignment || anchor == oar.AnchorReferencePublication)
				queued := mgr.Coordinator.Runtime.Kicks().LeasePolicyFeedback("session")
				if (len(queued.Entries) == 0) != inline {
					t.Fatalf("inline=%v queued=%d", inline, len(queued.Entries))
				}
				if inline {
					feedback, blocked, err := mgr.Coordinator.Feedback.RenderResult(t.Context(), anchor, res)
					testutil.FailErr(t, "render inline advisory", err)
					if blocked || feedback == nil || !strings.Contains(feedback.Body, "Frozen boundary observation") {
						t.Fatalf("inline feedback=%#v blocked=%v", feedback, blocked)
					}
				}
			})
		}
	}
}

func TestPolicyAdvisoryPersistenceUsesScreenedBytesAndAcknowledgesOnce(t *testing.T) {
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(sessionStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	renderer := advisoryTestManager(t).Coordinator.Feedback.Renderer()
	mgr.SetOARPipeline(nil, renderer)
	mgr.Runner.Transcript.SetRedactor(func(_ context.Context, msg api.Message) (api.Message, bool) {
		msg.Content = strings.ReplaceAll(msg.Content, "private-fixture", "screened-fixture")
		for n := range msg.ContentParts {
			msg.ContentParts[n].Content = strings.ReplaceAll(msg.ContentParts[n].Content, "private-fixture", "screened-fixture")
		}
		return msg, true
	})
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	for _, id := range []string{"first", "second"} {
		decision := &oar.Decision{Effect: oarcore.EffectNudge, Code: policycode.ToolArgsInvalid, Rule: "example/TOOL_ARGS_INVALID", Copy: map[string]string{"what": "private-fixture"}, Data: map[string]any{"subject": map[string]any{"kind": "task", "id": id}, "observation": "private-fixture"}}
		testutil.FailErr(t, "queue advisory", mgr.Coordinator.Guidance.DeliverAdvisories(t.Context(), sess.ID, oar.AnchorCoordinatorCloseoutCheck, decision))
	}
	messages, err := mgr.Coordinator.Guidance.TakePolicy(t.Context(), sess.ID)
	testutil.FailErr(t, "take feedback", err)
	if len(messages) != 1 || strings.Contains(messages[0].Content, "private-fixture") {
		t.Fatalf("delivery lost screening: %#v", messages)
	}
	var subjects []string
	for _, part := range messages[0].ContentParts {
		if strings.Contains(part.Content, "private-fixture") {
			t.Fatalf("part %q kept unscreened bytes: %q", part.Source, part.Content)
		}
		if part.Source != api.ContentSourcePolicyFeedback {
			continue
		}
		var entry guidance.PolicyFeedback
		testutil.FailErr(t, "decode policy feedback entry", json.Unmarshal([]byte(part.Content), &entry))
		if entry.Subject != nil {
			subjects = append(subjects, entry.Subject.ID)
		}
	}
	if !slices.Equal(subjects, []string{"first", "second"}) {
		t.Fatalf("policy feedback entries carry subjects %q, want first and second", subjects)
	}
	stored, err := sessionStore.Transcript.GetMessage(t.Context(), sess.ID, messages[0].ID)
	testutil.FailErr(t, "read stored feedback", err)
	if stored.Content != messages[0].Content {
		t.Fatal("model received different bytes from history")
	}
	again, err := mgr.Coordinator.Guidance.TakePolicy(t.Context(), sess.ID)
	testutil.FailErr(t, "take acknowledged feedback", err)
	if len(again) != 0 {
		t.Fatal("acknowledged feedback delivered twice")
	}
}
