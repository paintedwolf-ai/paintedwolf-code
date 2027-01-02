package workeroutcomes

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/pkg/api"
)

type FinalizePipeline interface {
	AnchorEnforced(string) bool
	EvaluateBlock(context.Context, string, *oar.GuardContext) (*oar.PipelineResult, error)
}
type SessionFacts interface {
	FillSessionFacts(context.Context, *oar.GuardContext, *api.Session, string, map[string]any)
}
type PolicyFeedback interface {
	RenderResult(context.Context, string, *oar.PipelineResult) (*guidance.Refusal, bool, error)
}

type ProfileReader interface {
	PromptToolProfile(context.Context, *api.Session) (string, error)
}

type DeliveryPolicy struct {
	pipeline FinalizePipeline
	facts    SessionFacts
	feedback PolicyFeedback
	sessions Sessions
	profiles ProfileReader
}

type DeliveryPolicyPorts struct {
	Pipeline FinalizePipeline
	Facts    SessionFacts
	Feedback PolicyFeedback
	Sessions Sessions
	Profiles ProfileReader
}

func NewDeliveryPolicy(ports DeliveryPolicyPorts) *DeliveryPolicy {
	return &DeliveryPolicy{pipeline: ports.Pipeline, facts: ports.Facts, feedback: ports.Feedback, sessions: ports.Sessions, profiles: ports.Profiles}
}
func (m *DeliveryPolicy) SetPipeline(pipeline FinalizePipeline) { m.pipeline = pipeline }

type DeliveryResult struct {
	Envelope workercompletion.WorkerCompletionEnvelope
	Blocked  bool
}

// The final envelope crosses policy once before parent delivery.
// Provisional report checks have their own native anchor and cannot replace it.
func (m *DeliveryPolicy) Evaluate(ctx context.Context, env workercompletion.WorkerCompletionEnvelope) (DeliveryResult, error) {
	out := DeliveryResult{Envelope: env}
	if env.State == string(api.WorkerSummaryStatusNeedsDecision) || m.pipeline == nil || !m.pipeline.AnchorEnforced(oar.AnchorWorkerFinalize) {
		return out, nil
	}
	if m.facts == nil || m.feedback == nil {
		return out, fmt.Errorf("worker delivery policy services unavailable")
	}
	gc := oar.NewGuardContext()
	m.facts.FillSessionFacts(ctx, gc, nil, "", nil)
	gc.Session.SessionID = env.ChildSessionID
	gc.ObserveWorkerSessionRole()
	m.registerWorkerSessionFacts(ctx, gc, env.ChildSessionID)
	gc.Grounding.WorkerSummaryPresent = strings.TrimSpace(env.Summary) != ""
	// The host's own notice is not part of what the worker is judged on.
	judged := env
	judged.PolicyNotice = ""
	gc.SetContentSegments([]oar.ContentSegment{{
		Content: workercompletion.FormatWorkerCompletionEnvelope(judged), Role: "assistant", Origin: "peer",
		Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted, Source: env.ChildSessionID,
	}})
	res, err := m.pipeline.EvaluateBlock(ctx, oar.AnchorWorkerFinalize, gc)
	if err != nil {
		return out, fmt.Errorf("evaluate worker delivery: %w", err)
	}
	if res == nil || res.Decision == nil {
		return out, nil
	}
	feedback, blocked, err := m.feedback.RenderResult(ctx, oar.AnchorWorkerFinalize, res)
	if err != nil {
		return out, fmt.Errorf("render worker delivery policy: %w", err)
	}
	text := res.Decision.Code.String()
	if feedback != nil && feedback.Body != "" {
		text = feedback.Body
	}
	if blocked {
		out.Blocked = true
		out.Envelope = env
		// Delivery rules limit worker content, never host settlement facts.
		out.Envelope.NextRound = env.NextRound
		out.Envelope.NextRefused = env.NextRefused
		out.Envelope.State = string(api.WorkerSummaryStatusPartial)
		out.Envelope.HintCode = res.Decision.Code.String()
		out.Envelope.PolicyNotice = text
		out.Envelope.Summary = ""
		out.Envelope.Body = ""
		out.Envelope.Rejected = nil
		out.Envelope.Proof = workercompletion.WorkerCompletionProof{}
		out.Envelope.Report = workercompletion.WorkerCompletionReport{}
		out.Envelope.DecisionRequest = nil
	} else if res.Decision.Effect == oarcore.EffectWarn || res.Decision.Effect == oarcore.EffectNudge {
		out.Envelope.PolicyNotice = strings.TrimSpace(env.PolicyNotice + "\n\n" + text)
	}
	return out, nil
}

// [OAR-FACT-9] Stored session metadata is read only by a selected fact consumer.
func (m *DeliveryPolicy) registerWorkerSessionFacts(ctx context.Context, gc *oar.GuardContext, sessionID string) {
	var once sync.Once
	var sessionErr error
	var workerSession *api.Session
	bindSession := func(gc *oar.GuardContext) error {
		once.Do(func() {
			if m.sessions == nil {
				return
			}
			sess, err := m.sessions.Get(ctx, sessionID)
			if err != nil {
				sessionErr = err
				return
			}
			if sess == nil {
				sessionErr = fmt.Errorf("[OAR-FACT-18] worker session %s unavailable", sessionID)
				return
			}
			workerSession = sess
			m.facts.FillSessionFacts(ctx, gc, sess, "", nil)
		})
		return sessionErr
	}
	gc.RegisterProvider("paintedwolf.session_posture", bindSession)
	if gc.Session.Principal == "" {
		gc.RegisterProvider("paintedwolf.principal", bindSession)
	}
	if len(gc.Session.PrincipalRoles) == 0 {
		gc.RegisterProvider("paintedwolf.principal_roles", bindSession)
	}
	gc.RegisterProvider("paintedwolf.tool_profile", func(gc *oar.GuardContext) error {
		if err := bindSession(gc); err != nil {
			return err
		}
		if workerSession == nil {
			return nil
		}
		profile, err := m.profiles.PromptToolProfile(ctx, workerSession)
		gc.Session.PermissionProfile = profile
		return err
	})
}
