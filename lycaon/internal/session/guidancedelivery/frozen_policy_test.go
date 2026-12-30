package guidancedelivery

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func frozenFeedbackService(t *testing.T) *Service {
	t.Helper()
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load feedback registry", err)
	return &Service{kicks: &kick.KickEngine{}, renderer: oar.NewRenderer(guidance.NewStaticRejectFormatter(hints), nil)}
}
func TestCopy1QueuesFrozenExtensionAdvisories(t *testing.T) {
	svc := frozenFeedbackService(t)
	decision := &oar.Decision{Effect: oarcore.EffectNudge, Code: policycode.ToolArgsInvalid, Rule: "example/TOOL_ARGS_INVALID", Copy: map[string]string{"what": "Frozen extension copy"}}
	testutil.FailErr(t, "queue frozen advisory", svc.queuePolicy(t.Context(), "session", oar.AnchorCoordinatorPostTurn, decision))
	lease := svc.kicks.LeasePolicyFeedback("session")
	if len(lease.Entries) != 1 {
		t.Fatalf("queued entries = %d", len(lease.Entries))
	}
	message, err := svc.policyMessage(t.Context(), lease)
	testutil.FailErr(t, "render queued feedback", err)
	text := message.Content
	if !strings.Contains(text, "Frozen extension copy") || !strings.Contains(text, policycode.ToolArgsInvalid.String()) {
		t.Fatalf("[OAR-COPY-1] extension advisory lost its rendered copy or identity: %q", text)
	}
}

func TestAppendHostKickMessageStampsCanonicalOrdinal(t *testing.T) {
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{ProviderID: "fixture", Model: "large"}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	svc := &Service{sessionStore: sessionStore.Sessions, transcriptStore: sessionStore.Transcript, transcript: transcript.New(sessionStore.Sessions, sessionStore.Transcript, sessionStore.Turns, sessionStore.People, nil), kicks: &kick.KickEngine{}}
	msg, err := svc.appendHostKickMessage(t.Context(), sess.ID, "coordinator.phase.entered", "", "Phase entered: act", nil)
	testutil.FailErr(t, "append host kick message", err)
	if msg.Ord != 1 || msg.Seq != 1 {
		t.Fatalf("kick message = (ord=%d, seq=%d), want (1, 1)", msg.Ord, msg.Seq)
	}
}
