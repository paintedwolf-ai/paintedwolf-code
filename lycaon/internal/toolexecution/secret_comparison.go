package toolexecution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsecrets"
)

// shownComparisonCommand bounds the command in a comparison's label.
const shownComparisonCommand = 200

// CompareSecrets compares texts that name secrets for one submitted command.
// Its approval is for that exact command, because the command learns the
// answer; each secret is asked about once while the command runs.
func (e *Executor) CompareSecrets(tc tools.ToolContext, command string) commandprogram.SecretComparison {
	if e == nil || e.Secrets == nil {
		return nil
	}
	c := &secretComparison{secrets: e.Secrets, tc: tc, command: command}
	return c.compare
}

type secretComparison struct {
	secrets *Secrets
	tc      tools.ToolContext
	command string

	mu       sync.Mutex
	approved []secretmatch.SecretFingerprint
}

func (c *secretComparison) compare(ctx context.Context, texts []string, match func([]string) (bool, error)) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.secrets.secretResolver == nil {
		return false, &toolrejection.ToolReject{Code: policycode.SecretReferenceUnavailable}
	}
	operands := make(map[string]any, len(texts))
	for i, text := range texts {
		operands["text_"+strconv.Itoa(i)] = text
	}
	identity := c.tc.Identity
	resolution, err := c.secrets.secretResolver(ctx, operands, secretcap.ResolveContext{
		ProjectID: strings.TrimSpace(identity.ProjectID), ChatSessionID: c.tc.ChatSessionID(),
		SessionID: strings.TrimSpace(identity.SessionID), ToolName: toolcontract.ToolCommand, ToolCallID: identity.ToolCallID,
	})
	if err != nil {
		return false, secretReferenceReject(err)
	}
	defer resolution.Finish(ctx)
	withhold := func(err error) (bool, error) {
		resolution.Withhold(ctx)
		return false, err
	}
	tc := c.tc
	tc.Effects.Secrets = resolution
	ctx = secretcap.WithResolution(ctx, resolution)
	if err := c.review(ctx, tc); err != nil {
		return withhold(err)
	}
	delivery, err := resolution.PrepareDelivery(ctx, nil)
	if err != nil {
		return withhold(toolrejection.HeldHandOffReject(string(secretmatch.SurfaceComparison), err))
	}
	values := make([]string, len(texts))
	for i, text := range texts {
		if values[i], err = resolution.Substitute(text); err != nil {
			return withhold(secretReferenceReject(err))
		}
	}
	delivery.Commit(ctx)
	equal, err := match(values)
	return equal, toolsecrets.ReferenceEchoesInError(resolution, err)
}

func (c *secretComparison) review(ctx context.Context, tc tools.ToolContext) error {
	known, err := tc.Effects.Secrets.Matches(c.secrets.secretMatcher, func(string) bool { return true })
	if err != nil {
		return argvSecretFaultReject(ctx, c.secrets, toolcontract.ToolCommand, tc, secretmatch.SurfaceComparison, secretmatch.Match{}, secretmatch.NewAskFault(secretmatch.FaultStageScreenUnwired, err))
	}
	if len(known) == 0 {
		return nil
	}
	finding := argvSecretFinding(secretmatch.SurfaceComparison, toolcontract.ToolCommand, tc, known[0], known)
	finding.CommandLine = c.secrets.secretMatcher.RedactString(ctx, c.command)
	finding.DestinationID, finding.DestinationLabel = comparisonRecipient(c.command, finding.CommandLine)
	finding.SecretNames = secretmatch.ManagedNames(known)
	finding.RecipientsLocal = true
	recipients, err := secretScreenRecipients(finding)
	if err != nil {
		return err
	}
	tc.Effects.Secrets.ApproveRelease(secretcap.Release{Fingerprints: c.approved, Recipients: recipients})

	attribution := secretmatch.AskAttributionFrom(ctx)
	attribution.ProjectID = tc.Identity.ProjectID
	attribution.SessionID = tc.Identity.SessionID
	attribution.ToolCallID = tc.Identity.ToolCallID
	ctx = secretmatch.WithAskAttribution(ctx, attribution)
	if err := c.secrets.resolveArgumentSecretFinding(ctx, toolcontract.ToolCommand, tc, secretmatch.SurfaceComparison, known[0], finding); err != nil {
		return err
	}
	for _, fingerprint := range finding.Fingerprints {
		if !slices.Contains(c.approved, fingerprint) {
			c.approved = append(c.approved, fingerprint)
		}
	}
	return nil
}

// comparisonRecipient is the submitted command, which learns the answer.
func comparisonRecipient(command, shown string) (id, label string) {
	sum := sha256.Sum256([]byte(command))
	shown = strings.Join(strings.Fields(shown), " ")
	if short := []rune(shown); len(short) > shownComparisonCommand {
		shown = string(short[:shownComparisonCommand]) + "…"
	}
	return "comparison:" + hex.EncodeToString(sum[:]), "Comparison in: " + shown
}
