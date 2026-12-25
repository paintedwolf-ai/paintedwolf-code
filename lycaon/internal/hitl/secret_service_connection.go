package hitl

import (
	"crypto/sha256"
	"encoding/base64"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

// Account for connections the selected action option would grant alongside the secret.
func uncoveredServicePorts(ports []uint16, authority []ApprovalAuthorityDelta, chatSessionID string) []uint16 {
	var proposed []LocalPort
	for _, delta := range authority {
		if delta.Kind != AuthorityGrant || delta.Grant == nil ||
			delta.Grant.Predicate.Category != ApprovalGrantCategoryLocalPort ||
			delta.Grant.Predicate.LocalPort == nil {
			continue
		}
		if delta.Grant.Scope == ApprovalGrantScopeChat && delta.Grant.ChatSessionID != chatSessionID {
			continue
		}
		proposed = append(proposed, *delta.Grant.Predicate.LocalPort)
	}
	return MissingServiceConnections(ports, proposed)
}

// MissingServiceConnections returns only the connections a service setup still needs to request.
func MissingServiceConnections(ports []uint16, grants []LocalPort) []uint16 {
	missing := slices.Clone(ports)
	for _, grant := range grants {
		if !grant.Valid() || !grant.Connect {
			continue
		}
		if grant.AnyPort {
			return nil
		}
		port, _ := grant.Number()
		missing = slices.DeleteFunc(missing, func(p uint16) bool { return p == port })
	}
	return missing
}

// secretServiceConnections returns one local_port grant delta per port named alongside setup.
func secretServiceConnections(action ProposedAction, permission *SecretPermission, option ApprovalOption) []ApprovalAuthorityDelta {
	subjects := LocalPortsFromDirections(false, nil, true, permission.ConnectPorts)
	ttl := 0
	if option.Rung == ApprovalRungDay {
		ttl = DayRungTTLSeconds
	}
	deltas := make([]ApprovalAuthorityDelta, 0, len(subjects))
	for _, lp := range subjects {
		lpCopy := lp
		key := strings.Join([]string{action.Scope.ProjectID, action.Scope.ChatSession(), lpCopy.Pattern(), string(option.Rung)}, "\x00")
		grant := ApprovalGrant{
			ID: serviceConnectionID(key), Scope: ApprovalGrantScopeChat, ChatSessionID: action.Scope.ChatSession(),
			ProjectID: action.Scope.ProjectID, ProjectDir: action.Scope.ProjectDir,
			Predicate: ApprovalGrantPredicate{Category: ApprovalGrantCategoryLocalPort, Pattern: lpCopy.Pattern(), LocalPort: &lpCopy},
			Title:     "Connect to approved local services", Coverage: lpCopy.Coverage(),
			GrantedAt: time.Now().UTC(), TTLSeconds: ttl, ExpiresWhen: ExpiresWhenChatDeleted, ReaskWhen: "a different local port is needed",
			Source: "checkpoint",
		}
		deltas = append(deltas, ApprovalAuthorityDelta{Kind: AuthorityGrant, Grant: &grant})
	}
	return deltas
}

func secretServiceConnectionTarget(ports []uint16) ApprovalTarget {
	subjects := LocalPortsFromDirections(false, nil, true, ports)
	if len(subjects) == 1 {
		return ApprovalTarget{Kind: api.ApprovalTargetKindLocalPort, Label: subjects[0].TargetLabel(), Details: subjects[0].TargetDetails()}
	}
	return ApprovalTarget{Kind: api.ApprovalTargetKindLocalPort, Label: "Local connections on ports " + servicePortLabel(ports),
		Details: map[string]any{"ports": ports, "connect": true}}
}

func serviceConnectionID(key string) string {
	digest := sha256.Sum256([]byte(key))
	return "grant_" + base64.RawURLEncoding.EncodeToString(digest[:])
}

func servicePortLabel(ports []uint16) string {
	parts := make([]string, len(ports))
	for i, port := range ports {
		parts[i] = strconv.Itoa(int(port))
	}
	return strings.Join(parts, ", ")
}

// Local connection authority lasts for the chat, independently of secret permission expiry.
func attachSecretServiceConnections(action ProposedAction, screen *SecretScreen, options []ApprovalOption) []ApprovalOption {
	if screen == nil || len(screen.ConnectPorts) == 0 {
		return options
	}
	permission := &SecretPermission{Screen: *screen, ConnectPorts: screen.ConnectPorts}
	for i := range options {
		option := &options[i]
		if option.Disabled || option.Group != "" || option.Kind == ApprovalOptionCurrentAction || option.DecisionAction != ApprovalOptionApprove {
			continue
		}
		option.Authority = append(append([]ApprovalAuthorityDelta(nil), option.Authority...), secretServiceConnections(action, permission, *option)...)
		option.Coverage += "; local connections on ports " + servicePortLabel(screen.ConnectPorts) + " until this chat is deleted"
		if option.Rung == ApprovalRungDay {
			option.Coverage += " or one day passes"
		}
	}
	return options
}
