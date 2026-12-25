package policyfacts

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/secretmint"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/pkg/api"
)

// credentialDecisions counts, per session, the credential.assignment
// occurrences for each fingerprint that delivered a decision. A monitored rule
// delivers none, so it never suppresses a later warning.
type credentialDecisions struct {
	mu   sync.Mutex
	seen map[string]map[secretmatch.SecretFingerprint]int64
}

func (s *credentialDecisions) count(sessionID string, fp secretmatch.SecretFingerprint) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seen[sessionID][fp]
}

func (s *credentialDecisions) record(sessionID string, fp secretmatch.SecretFingerprint) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen == nil {
		s.seen = map[string]map[secretmatch.SecretFingerprint]int64{}
	}
	if s.seen[sessionID] == nil {
		s.seen[sessionID] = map[secretmatch.SecretFingerprint]int64{}
	}
	s.seen[sessionID][fp]++
}

// HarvestedFingerprint reports whether a fingerprint is in the harvest set.
type HarvestedFingerprint func(rootSessionID string, fp secretmatch.SecretFingerprint) bool

// SetCredentialSlotProvider supplies recognition from the current catalog view.
func (m *Service) SetCredentialSlotProvider(provider func(context.Context, *api.Session) *secretmint.Inspector) {
	if m != nil {
		m.credentialSlots = provider
	}
}

// SetSecretFingerprinter installs the device HMAC used for harvest identity.
func (m *Service) SetSecretFingerprinter(fp *secretmatch.Fingerprinter) {
	if m != nil {
		m.secretFP = fp
	}
}

// SetHarvestedFingerprint installs the harvest membership query.
func (m *Service) SetHarvestedFingerprint(fn HarvestedFingerprint) {
	if m != nil {
		m.harvestHas = fn
	}
}

func (m *Service) SetIgnoredCredentialCandidate(fn func(context.Context, string, string) bool) {
	m.ignoredCredentialCandidate = fn
}

// candidateContext publishes observations; rules own thresholds and counters.
func (m *Service) candidateContext(ctx context.Context, sess *api.Session, tool string, args map[string]any, candidate secretmint.Candidate) *oar.GuardContext {
	gc := oar.NewGuardContext()
	m.FillSessionFacts(ctx, gc, sess, tool, args)
	gc.FeedbackData = map[string]any{"assignment": candidate.Assignment}
	if m.secretFP != nil {
		gc.FeedbackData["subject"] = map[string]any{"kind": "credential", "id": string(m.secretFP.Fingerprint(candidate.Value))}
	}
	gc.RegisterProvider("paintedwolf.assignment", func(gc *oar.GuardContext) error {
		gc.Credential.Assignment = candidate.Assignment
		return nil
	})
	ignored := m.ignoredCredentialCandidate != nil && m.ignoredCredentialCandidate(ctx, sess.ProjectID, candidate.Value)
	gc.RegisterProvider("paintedwolf.credential_ignored", func(gc *oar.GuardContext) error {
		gc.Credential.CredentialIgnored = ignored
		return nil
	})
	var measurements secretmint.Measurements
	measured := false
	measure := func() secretmint.Measurements {
		if !measured {
			measurements = candidate.Measurements()
			measured = true
		}
		return measurements
	}
	gc.RegisterProvider("paintedwolf.listed", func(gc *oar.GuardContext) error {
		gc.Credential.Listed = measure().Listed
		return nil
	})
	gc.RegisterProvider("paintedwolf.credential_length", func(gc *oar.GuardContext) error {
		gc.Credential.CredentialLength = int64(measure().Length)
		return nil
	})
	gc.RegisterProvider("paintedwolf.credential_distinct_words", func(gc *oar.GuardContext) error {
		gc.Credential.CredentialDistinctWords = int64(measure().DistinctWords)
		return nil
	})
	gc.RegisterProvider("paintedwolf.credential_longest_run", func(gc *oar.GuardContext) error {
		gc.Credential.CredentialLongestRun = int64(measure().LongestRun)
		return nil
	})
	gc.RegisterProvider("paintedwolf.credential_run_classes", func(gc *oar.GuardContext) error {
		gc.Credential.CredentialRunClasses = int64(measure().RunClasses)
		return nil
	})
	fingerprint := func() (secretmatch.SecretFingerprint, error) {
		if m.secretFP == nil {
			return "", fmt.Errorf("[OAR-FACT-18] credential_fingerprint provider unavailable")
		}
		return m.secretFP.Fingerprint(candidate.Value), nil
	}
	gc.RegisterProvider("paintedwolf.credential_fingerprint", func(gc *oar.GuardContext) error {
		fp, err := fingerprint()
		if err != nil {
			return err
		}
		gc.Credential.CredentialFingerprint = string(fp)
		return nil
	})
	gc.RegisterProvider("paintedwolf.credential_decisions", func(gc *oar.GuardContext) error {
		fp, err := fingerprint()
		if err != nil {
			return err
		}
		gc.Counters.CredentialDecisions = m.credentialDecisions.count(sess.ID, fp)
		return nil
	})
	gc.RegisterProvider("paintedwolf.credential_harvested", func(gc *oar.GuardContext) error {
		fp, err := fingerprint()
		if err != nil {
			return err
		}
		if m.harvestHas == nil {
			return fmt.Errorf("[OAR-FACT-18] credential_harvested provider unavailable")
		}
		root := sessiontree.RootID(ctx, m.sessionStore, sess.ID)
		gc.Credential.CredentialHarvested = m.harvestHas(root, fp)
		return nil
	})
	return gc
}

// newTypedCandidates leaves out what an earlier call already typed in full.
func newTypedCandidates(inspector *secretmint.Inspector, tool string, typed hitl.TypedAction) []secretmint.Candidate {
	earlier := inspector.Inspect(tool, typed.Earlier)
	return slices.DeleteFunc(inspector.Inspect(tool, typed.Args), func(candidate secretmint.Candidate) bool {
		return slices.Contains(earlier, candidate)
	})
}

// evaluateCredentialCandidates emits one occurrence per literal assignment.
func (m *Service) evaluateCredentialCandidates(ctx context.Context, sess *api.Session, tool string, args map[string]any, typed *hitl.TypedAction, original, output string) (string, guidance.ToolResultFacts) {
	facts := guidance.ToolResultFacts{}
	if m.credentialSlots == nil || m.Pipeline == nil || !m.Pipeline.AnchorEnforced(oar.AnchorCredentialAssignment) {
		return output, facts
	}
	inspector := m.credentialSlots(ctx, sess)
	candidates := inspector.Inspect(tool, args)
	if typed != nil {
		args, candidates = typed.Args, newTypedCandidates(inspector, tool, *typed)
	}
	for _, candidate := range candidates {
		gc := m.candidateContext(ctx, sess, tool, args, candidate)
		gc.SetContentSegments(toolSegments(tool, original))
		res, err := m.Pipeline.EvaluateBlock(ctx, oar.AnchorCredentialAssignment, gc)
		if err == nil && res != nil && res.Decision != nil && m.secretFP != nil {
			m.credentialDecisions.record(sess.ID, m.secretFP.Fingerprint(candidate.Value))
		}
		if err != nil {
			facts.ContentReplaced = true
			return "", facts.WithOutcome(api.ToolResultOutcomeError)
		}
		var contribution guidance.ToolResultFacts
		output, contribution = m.feedback.DeliverPostToolResult(ctx, oar.AnchorCredentialAssignment, output, res)
		facts = facts.Then(contribution)
		if !facts.Succeeded() {
			break
		}
	}
	return output, facts
}
