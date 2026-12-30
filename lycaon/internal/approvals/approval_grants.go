package approvals

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// ApprovalGrants maps active host authority to the revoke-management wire shape.
// One-use permits (scope=once) and internal-only categories without a wire
// representation are never listed.
func ApprovalGrants(grants []hitl.ApprovalGrant) []wire.ApprovalGrant {
	now := time.Now().UTC()
	out := make([]wire.ApprovalGrant, 0, len(grants))
	for _, grant := range grants {
		if grant.Scope == hitl.ApprovalGrantScopeOnce {
			continue
		}
		spec, ok := hitl.ApprovalGrantCategorySpecFor(grant.Predicate.Category)
		if !ok || spec.WireCategory == "" {
			continue
		}
		grantedAt := grant.GrantedAt.UTC()
		var expiresAt *time.Time
		if grant.ExpiresAt != nil {
			expires := grant.ExpiresAt.UTC()
			expiresAt = &expires
		}
		row := wire.ApprovalGrant{
			ElevatedEffects: hitl.ElevatedGrantEffects(grant),
			ID:              grant.ID,
			Scope:           wire.ApprovalGrantScope(grant.Scope),
			Reach:           grant.Reach(),
			Category:        spec.WireCategory,
			Title:           grant.Title,
			Coverage:        grant.Coverage,
			GrantedAt:       grantedAt,
			ExpiresAt:       expiresAt,
			ExpiresWhen:     grant.ExpiresWhen,
			ReaskWhen:       grant.ReaskWhen,
			ProjectID:       grant.ProjectID,
			ProjectDir:      grant.ProjectDir,
			ChatSessionID:   grant.ChatSessionID,
			Source:          grant.Source,
			Unavailable:     grant.Unavailable,
		}
		row.Expired = expiresAt != nil && !expiresAt.After(now)
		populateGrantSubject(&row, grant)
		out = append(out, row)
	}
	return out
}

func populateGrantSubject(row *wire.ApprovalGrant, grant hitl.ApprovalGrant) {
	switch grant.Predicate.Category {
	case hitl.ApprovalGrantCategoryPath:
		populatePathSubject(row, grant)
	case hitl.ApprovalGrantCategoryLocalPort:
		populateLocalPortSubject(row, grant)
	case hitl.ApprovalGrantCategorySocketPath, hitl.ApprovalGrantCategorySocketCapability:
		annotateSocketGrant(row, grant)
	case hitl.ApprovalGrantCategoryDirectIP:
		populateDirectIPSubject(row, grant)
	case hitl.ApprovalGrantCategoryHost:
		populateHostSubject(row, grant)
	case hitl.ApprovalGrantCategoryActionSet:
		populateActionSetSubject(row, grant)
	case hitl.ApprovalGrantCategoryHostResource:
		populateHostResourceSubject(row, grant)
	case hitl.ApprovalGrantCategorySecret, hitl.ApprovalGrantCategorySecretRedact:
		populateSecretSubject(row, grant)
	case hitl.ApprovalGrantCategoryPackageCoordinate:
		label := fallbackLabel(grant.Predicate.Pattern, grant.Title)
		row.Subject = wire.ApprovalSubject{
			Kind:    wire.ApprovalSubjectKindPackageSet,
			Title:   label,
			Targets: []wire.ApprovalTarget{{Kind: wire.ApprovalTargetKindPackage, Label: label}},
		}
	case hitl.ApprovalGrantCategoryExecutionCapability:
		populateExecutionCapabilitySubject(row, grant)
	default:
		label := fallbackLabel(grant.Predicate.Pattern, grant.Title)
		row.Subject = wire.ApprovalSubject{
			Kind:    wire.ApprovalSubjectKindAction,
			Title:   label,
			Targets: []wire.ApprovalTarget{{Kind: wire.ApprovalTargetKind(grant.Predicate.Category), Label: label}},
		}
	}
}

func populatePathSubject(row *wire.ApprovalGrant, grant hitl.ApprovalGrant) {
	p := pathgrant.Path{
		Path:   strings.TrimSpace(grant.Predicate.Pattern),
		Access: pathgrant.AccessWrite,
		Tree:   false,
	}
	if grant.Predicate.Path != nil {
		p = *grant.Predicate.Path
	}
	displayPath := strings.TrimSpace(grant.ApprovedPath)
	if displayPath == "" {
		displayPath = p.Path
	}
	kind := wire.ApprovalSubjectKindPathAccess
	summary := pathScopeSummary(displayPath, p.Tree)
	if p.Access == pathgrant.AccessWrite && p.Tree {
		if _, err := os.Lstat(p.Path); err != nil {
			row.Unavailable = true
		}
	}
	label := fallbackLabel(displayPath, grant.Title)
	details := map[string]any{
		"path":   displayPath,
		"access": string(p.Access),
		"tree":   p.Tree,
	}
	if p.Path != "" && p.Path != displayPath {
		details["resolved_path"] = p.Path
	}
	row.Subject = wire.ApprovalSubject{
		Kind:    kind,
		Title:   label,
		Summary: summary,
		Targets: []wire.ApprovalTarget{{
			Kind:    wire.ApprovalTargetKindPath,
			Label:   label,
			Details: details,
		}},
	}
}

func populateLocalPortSubject(row *wire.ApprovalGrant, grant hitl.ApprovalGrant) {
	label := strings.TrimSpace(grant.Predicate.Pattern)
	var details map[string]any
	if lp := grant.Predicate.LocalPort; lp != nil {
		if label == "" {
			label = lp.Pattern()
		}
		details = lp.TargetDetails()
	}
	label = fallbackLabel(label, grant.Title)
	row.Subject = wire.ApprovalSubject{
		Kind:    wire.ApprovalSubjectKindLocalPort,
		Title:   label,
		Summary: localPortSummary(grant.Predicate.LocalPort, label),
		Targets: []wire.ApprovalTarget{{Kind: wire.ApprovalTargetKindLocalPort, Label: label, Details: details}},
	}
}

func localPortSummary(lp *hitl.LocalPort, fallback string) string {
	if lp == nil {
		return "Local port " + fallback
	}
	var action string
	switch {
	case lp.Listen && lp.Connect:
		action = "Listen and connect on"
	case lp.Listen:
		action = "Listen on"
	case lp.Connect:
		action = "Connect to"
	default:
		action = "Local access on"
	}
	if lp.AnyPort {
		return action + " any local port"
	}
	if lp.Port > 0 {
		return fmt.Sprintf("%s localhost:%d", action, lp.Port)
	}
	return action + " " + fallback
}

func populateDirectIPSubject(row *wire.ApprovalGrant, grant hitl.ApprovalGrant) {
	commandSummary := strings.TrimSpace(grant.Predicate.Pattern)
	var details map[string]any
	if d := grant.Predicate.DirectIP; d != nil {
		if s := strings.TrimSpace(d.Lease.CommandSummary); s != "" {
			commandSummary = s
		}
		if len(d.Lease.DeclaredDestinations) > 0 {
			details = map[string]any{
				"declared_destinations": append([]string(nil), d.Lease.DeclaredDestinations...),
			}
		}
	}
	if commandSummary != "" {
		if details == nil {
			details = map[string]any{}
		}
		details["command_summary"] = commandSummary
	}
	targetLabel := fallbackLabel(commandSummary, hitl.DirectNetworkTitle)
	row.Subject = wire.ApprovalSubject{
		Kind:    wire.ApprovalSubjectKindDirectIP,
		Title:   hitl.DirectNetworkTitle,
		Targets: []wire.ApprovalTarget{{Kind: wire.ApprovalTargetKindDirectIP, Label: targetLabel, Details: details}},
	}
}

func populateHostSubject(row *wire.ApprovalGrant, grant hitl.ApprovalGrant) {
	label := fallbackLabel(grant.Predicate.Pattern, grant.Title)
	var details map[string]any
	summary := "Outbound requests to " + label
	if h := grant.Predicate.Host; h != nil && h.Valid() {
		details = map[string]any{
			"pattern": h.Pattern,
			"port":    h.Port,
		}
		if h.Port > 0 {
			summary = fmt.Sprintf("Outbound requests to %s:%d", h.Pattern, h.Port)
		} else {
			summary = "Outbound requests to " + h.Pattern
		}
	}
	row.Subject = wire.ApprovalSubject{
		Kind:    wire.ApprovalSubjectKindDestinationSet,
		Title:   label,
		Summary: summary,
		Targets: []wire.ApprovalTarget{{Kind: wire.ApprovalTargetKindDestination, Label: label, Details: details}},
	}
}

func populateActionSetSubject(row *wire.ApprovalGrant, grant hitl.ApprovalGrant) {
	count := len(grant.ExactActionSet)
	if count < 1 {
		count = 1
	}
	label := "1 approved command"
	if count != 1 {
		label = fmt.Sprintf("%d approved commands", count)
	}
	row.Subject = wire.ApprovalSubject{
		Kind:  wire.ApprovalSubjectKindActionSet,
		Title: label,
		Targets: []wire.ApprovalTarget{{
			Kind:    wire.ApprovalTargetKindActionSet,
			Label:   label,
			Details: map[string]any{"action_count": count},
		}},
	}
}

func populateHostResourceSubject(row *wire.ApprovalGrant, grant hitl.ApprovalGrant) {
	ids := splitResourceIDs(grant.Predicate.Pattern)
	targets := make([]wire.ApprovalTarget, 0, max(1, len(ids)))
	for _, id := range ids {
		targets = append(targets, wire.ApprovalTarget{Kind: wire.ApprovalTargetKindHostResource, Label: id})
	}
	title := strings.Join(ids, ", ")
	if len(targets) == 0 {
		title = fallbackLabel(grant.Predicate.Pattern, grant.Title)
		targets = append(targets, wire.ApprovalTarget{Kind: wire.ApprovalTargetKindHostResource, Label: title})
	}
	row.Subject = wire.ApprovalSubject{
		Kind:    wire.ApprovalSubjectKindAction,
		Title:   title,
		Targets: targets,
	}
}

func populateSecretSubject(row *wire.ApprovalGrant, grant hitl.ApprovalGrant) {
	title := strings.Join(grant.SecretNames, ", ")
	if strings.TrimSpace(title) == "" {
		title = secretGrantPattern(len(grant.SecretFingerprints))
	}
	targets := make([]wire.ApprovalTarget, 0, max(1, len(grant.SecretNames))+len(grant.SecretRecipients))
	for _, name := range grant.SecretNames {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			targets = append(targets, wire.ApprovalTarget{Kind: wire.ApprovalTargetKindSecret, Label: trimmed})
		}
	}
	if len(targets) == 0 {
		targets = append(targets, wire.ApprovalTarget{Kind: wire.ApprovalTargetKindSecret, Label: title})
	}
	for _, recipient := range hitl.WireSecretRecipients(grant.SecretRecipients) {
		targets = append(targets, wire.ApprovalTarget{
			Kind:  wire.ApprovalTargetKindSecretRecipient,
			Label: recipient.Label,
			Details: map[string]any{
				"surface": recipient.Surface,
				"kind":    string(recipient.Kind),
			},
		})
	}
	row.Subject = wire.ApprovalSubject{
		Kind:    wire.ApprovalSubjectKindSecret,
		Title:   title,
		Targets: targets,
	}
}

func pathScopeSummary(canonical string, tree bool) string {
	trimmed := strings.TrimSpace(canonical)
	if trimmed == "" || trimmed == "/" {
		if tree {
			return "everything in /"
		}
		return "/"
	}
	base := filepath.Base(trimmed)
	if base == "" || base == "/" || base == "." {
		if tree {
			return "everything in /"
		}
		return "/"
	}
	if tree {
		return "everything in " + base + "/"
	}
	return base + " only"
}

func populateExecutionCapabilitySubject(row *wire.ApprovalGrant, grant hitl.ApprovalGrant) {
	capability := strings.TrimSpace(grant.Predicate.Pattern)
	kind := wire.ApprovalSubjectKindHostExecution
	var label string
	switch capability {
	case "host_execution":
		label = hitl.HostExecutionTitle
	case "process_control":
		kind = wire.ApprovalSubjectKindProcessControl
		label = hitl.ProcessControlTitle
	case "credential_store":
		kind = wire.ApprovalSubjectKindCredentialStore
		label = hitl.CredentialStoreTitle
	case "process_list":
		kind = wire.ApprovalSubjectKindAction
		label = hitl.ProcessListTitle
	case "process_signal":
		kind = wire.ApprovalSubjectKindActionSet
		label = hitl.ProcessSignalTitle
	default:
		label = fallbackLabel(grant.Title, hitl.HostExecutionTitle)
	}
	row.Subject = wire.ApprovalSubject{
		Kind:    kind,
		Title:   label,
		Targets: []wire.ApprovalTarget{{Kind: wire.ApprovalTargetKind(kind), Label: label}},
	}
}

func secretGrantPattern(count int) string {
	if count == 1 {
		return "1 detected secret"
	}
	return fmt.Sprintf("%d detected secrets", count)
}

func annotateSocketGrant(row *wire.ApprovalGrant, grant hitl.ApprovalGrant) {
	approved := strings.TrimSpace(grant.ApprovedPath)
	resolved := strings.TrimSpace(grant.ResolvedPath)
	if approved == "" {
		approved = strings.TrimSpace(grant.Predicate.Pattern)
	}
	if resolved == "" {
		resolved = approved
	}
	row.EffectiveAuthority = wire.SocketCapabilityAuthorityOutsideSandboxDaemon
	row.AuthorityWarning = wire.SocketGrantAuthorityWarning
	row.RevokeAppliesTo = wire.SocketGrantRevokeAppliesTo
	if row.Source == "" {
		row.Source = grant.Source
	}
	if approved == "" {
		row.Unavailable = true
	} else {
		g := confine.SocketGrant{ApprovedPath: approved, ResolvedPath: resolved, Binding: grant.Binding}
		if err := confine.RevalidateSocketGrant(g); err != nil {
			now, rerr := confine.ResolveSocketRequest(approved)
			if rerr != nil {
				row.Unavailable = true
			} else if now.ResolvedPath != resolved {
				row.Repointed = true
				resolved = now.ResolvedPath
			} else {
				row.Unavailable = true
			}
		}
	}
	label := fallbackLabel(approved, grant.Title)
	row.Subject = wire.ApprovalSubject{
		Kind:  wire.ApprovalSubjectKindSocketSet,
		Title: label,
		Targets: []wire.ApprovalTarget{{
			Kind:  wire.ApprovalTargetKindSocket,
			Label: label,
			Details: map[string]any{
				"approved_path": approved,
				"resolved_path": resolved,
			},
		}},
	}
}

func fallbackLabel(primary, secondary string) string {
	if s := strings.TrimSpace(primary); s != "" {
		return s
	}
	if s := strings.TrimSpace(secondary); s != "" {
		return s
	}
	return "approval"
}

func splitResourceIDs(pattern string) []string {
	parts := strings.Split(pattern, ",")
	out := make([]string, 0, len(parts))
	for _, id := range parts {
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
