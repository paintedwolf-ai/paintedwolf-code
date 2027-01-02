package hitl

import (
	"crypto/sha256"
	"encoding/base64"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/pkg/api"
)

// quietRecordIDPrefix starts quiet record IDs in the approval ID space that
// quiets share with grants. QuietRecordID writes the prefix and a SHA-256
// digest; IsQuietRecordID accepts exactly that form.
const quietRecordIDPrefix = "quiet_"

// IsQuietRecordID reports an ID of the form QuietRecordID mints. Other IDs
// that share the prefix, such as quiet approval option IDs, do not match.
func IsQuietRecordID(id string) bool {
	digest, ok := strings.CutPrefix(id, quietRecordIDPrefix)
	if !ok {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(digest)
	return err == nil && len(raw) == sha256.Size
}

// QuietRecordID is the opaque quiet record ID for a chat/key/ttl triple.
func QuietRecordID(chatSessionID, key string, ttlSeconds int) string {
	if ttlSeconds < 0 {
		ttlSeconds = 0
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{
		strings.TrimSpace(chatSessionID),
		strings.TrimSpace(key),
		"ttl",
		strconv.Itoa(ttlSeconds),
	}, "\x00")))
	return quietRecordIDPrefix + base64.RawURLEncoding.EncodeToString(sum[:])
}

// AskQuiet suppresses later asks of one key. It does not satisfy a gate.
type AskQuiet struct {
	ElevatedEffects  []api.ElevatedAccessEffect `json:"elevated_effects,omitempty"`
	ID               string                     `json:"id"`
	OwnerOperationID string                     `json:"-"`
	ChatSessionID    string                     `json:"chat_session_id"`
	Key              string                     `json:"key"`
	Label            string                     `json:"label"`
	ExpiresAt        *time.Time                 `json:"expires_at,omitempty"`
	Suppressed       int                        `json:"suppressed"`
	CreatedAt        time.Time                  `json:"created_at"`
	SessionTitle     string                     `json:"session_title,omitempty"`
}

// QuietSubject is one quietable reason segment with its typed gate, store key, and label.
type QuietSubject struct {
	Gate            api.ApprovalGate
	ElevatedEffects []api.ElevatedAccessEffect
	Segment         string
	Key             string
	Label           string
}

// QuietSubjectsFromDecision scopes quiets to gate subjects.
// Secret segments include seam and host; carve-outs include the exact action digest.
func QuietSubjectsFromDecision(d *gate.Decision, secret *SecretScreen, actionDigest string) []QuietSubject {
	if d == nil || !d.OffersQuiet() || strings.TrimSpace(actionDigest) == "" {
		return nil
	}
	reasons := d.ParsedReasons()
	out := make([]QuietSubject, 0, len(reasons))
	for _, reason := range reasons {
		segment := reason.Segment()
		subj := QuietSubject{
			Gate:            reason.Gate,
			ElevatedEffects: reason.ElevatedEffects(),
			Segment:         segment,
			Key:             segment,
			Label:           quietLabel(reason, secret),
		}
		switch {
		case reason.ExactActionQuiet():
			subj.Key = segment + "\x00action:" + strings.TrimSpace(actionDigest)
			subj.Label = QuietLabelThisExactAction
		case reason.Gate == api.GateSecretOutbound && secret != nil:
			subj.Key = secretQuietKey(segment, secret)
			subj.Label = secretQuietLabel(secret)
		}
		out = append(out, subj)
		if reason.Gate != api.GateUnobservedChannel {
			continue
		}
		// A rule that the card did not name is not quieted with it.
		for _, fact := range d.Cited {
			if fact.Key == gate.FactUnheldPathRule {
				out = append(out, QuietSubject{
					Gate: reason.Gate, Segment: segment, Key: segment + "\x00path_rule:" + fact.Value,
					Label: "your path rule for " + fact.Value,
				})
			}
		}
	}
	return out
}

func secretQuietKey(segment string, secret *SecretScreen) string {
	seam := strings.TrimSpace(secret.Surface)
	host := strings.TrimSpace(secret.DestinationLabel)
	if host == "" {
		host = strings.TrimSpace(secret.DestinationID)
	}
	return strings.Join([]string{segment, "seam:" + seam, "host:" + host}, "\x00")
}

// quietLabel is the coverage noun for one structured gate reason.
func quietLabel(reason gate.Reason, secret *SecretScreen) string {
	switch reason.Gate {
	case api.GateAuthorityMisuse:
		return strings.ReplaceAll(reason.Subject, "/", " / ")
	case api.GateOutsideRootsWrite, api.GateOutsideRootsRead:
		if reason.FileMode != "" && reason.FileDir != "" {
			return string(reason.FileMode) + "s under " + reason.FileDir
		}
		return reason.Subject
	case api.GateSensitiveLocation:
		return strings.ReplaceAll(reason.Subject, "-", " ")
	case api.GateUnobservedChannel:
		if label := unobservedChannelQuietLabel(reason.UnobservedKind); label != "" {
			return label
		}
		return reason.Subject
	case api.GateUserRule:
		if reason.RuleCategory != "" && reason.RulePattern != "" {
			return "your " + reason.RuleCategory + " rule for " + reason.RulePattern
		}
		return reason.Subject
	case api.GateUnreadCommand:
		return "commands started by " + reason.Subject + " that the app cannot name"
	case api.GateSecretOutbound:
		if secret != nil {
			return secretQuietLabel(secret)
		}
		return reason.Subject
	case api.GateAgentPolicyChange, api.GateConsentDrift,
		api.GateRemotePackageExecution, api.GateRemotePackageExecutionKnown,
		api.GateSecretExposedOutbound, api.GateAgentChosenOutbound,
		api.GateFirstHost, api.GateMCPUnleased,
		api.GateExplicitApprovalRequest, api.GateCapabilityWidening,
		api.GateIncompleteFacts:
		if secret != nil {
			return secretQuietLabel(secret)
		}
		return reason.Subject
	default:
		if secret != nil {
			return secretQuietLabel(secret)
		}
		return reason.Subject
	}
}

func unobservedChannelQuietLabel(kind gate.UnobservedChannelKind) string {
	switch kind {
	case gate.UnobservedHostExecution:
		return "this exact command outside the sandbox"
	case gate.UnobservedProcessControl:
		return "this exact command with process control"
	case gate.UnobservedCredentialStore:
		return "this exact command reading the OS credential store"
	case gate.UnobservedDirectIP:
		return "direct network access"
	case gate.UnobservedUnconfined:
		return "commands that run unconfined"
	case gate.UnobservedSockets:
		return "this local service"
	case gate.UnobservedNativeProcess:
		return ""
	default:
		return ""
	}
}

func secretQuietLabel(secret *SecretScreen) string {
	rule := firstNonEmpty(secret.RuleTitle, secret.RuleID)
	host := firstNonEmpty(secret.DestinationLabel, secret.DestinationID)
	seam := firstNonEmpty(secret.SurfaceLabel, secret.Surface)
	switch {
	case host != "" && seam != "":
		return rule + " → " + host + " over " + seam
	case host != "":
		return rule + " → " + host
	case seam != "":
		return rule + " over " + seam
	default:
		return rule
	}
}

// DecisionFullyQuieted reports whether every firing gate has a covered quiet
// subject. A gate with no reason segment keeps the card.
func DecisionFullyQuieted(d *gate.Decision, secret *SecretScreen, actionDigest string, covers func(key string) bool) bool {
	if d == nil || covers == nil {
		return false
	}
	subjects := QuietSubjectsFromDecision(d, secret, actionDigest)
	if len(subjects) == 0 {
		return false
	}
	represented := make(map[api.ApprovalGate]struct{}, len(subjects))
	for _, subj := range subjects {
		if !covers(subj.Key) {
			return false
		}
		represented[subj.Gate] = struct{}{}
	}
	for _, g := range d.Gates() {
		if _, ok := represented[g]; !ok {
			return false
		}
	}
	return true
}
