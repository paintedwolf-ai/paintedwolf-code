package hitl

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/pathgrant"
)

func (o ApprovalOption) validateGrantIdentities() error {
	// Disabled placeholders do not require a durable grant identity.
	if o.Disabled {
		return nil
	}
	for _, delta := range o.Authority {
		if delta.Grant == nil {
			continue
		}
		if err := delta.Grant.ValidateDurableIdentity(); err != nil {
			return err
		}
	}
	return nil
}

func (o ApprovalOption) validateKind() error {
	reusable := false
	for _, delta := range o.Authority {
		switch delta.Kind {
		case AuthorityGenericGrant:
			if delta.Grant == nil || delta.Grant.Scope != ApprovalGrantScopeOnce {
				reusable = true
			}
		case AuthoritySocketChat, AuthorityDirectIPChat, AuthorityWriteRootChat,
			AuthorityReadPathChat, AuthorityLocalListenChat, AuthorityLoopbackConnectChat, AuthorityGrantedPath,
			AuthorityTrustDestination:
			reusable = true
		case AuthorityCurrentAction, AuthoritySocketPermit, AuthorityDirectIPPermit, AuthorityControlPlanePermit, AuthorityAskQuiet:
		}
	}
	switch o.Kind {
	case ApprovalOptionCurrentAction:
		if o.Scope != "" || o.DecisionAction != ApprovalOptionApprove {
			return fmt.Errorf("current-action option has invalid scope or decision")
		}
		if o.Rung != ApprovalRungOnce && o.Rung != ApprovalRungUnchanged {
			return fmt.Errorf("current-action option has invalid rung %q", o.Rung)
		}
		if reusable {
			return fmt.Errorf("current-action option contains reusable authority")
		}
	case ApprovalOptionLease:
		if o.Scope != ApprovalGrantScopeChat && o.Scope != ApprovalGrantScopeProject && o.Scope != ApprovalGrantScopeDevice {
			return fmt.Errorf("lease option has invalid scope")
		}
		if o.Rung != ApprovalRungDay && o.Rung != ApprovalRungChat && o.Rung != ApprovalRungProject && o.Rung != ApprovalRungDevice {
			return fmt.Errorf("lease option has invalid rung %q", o.Rung)
		}
		if o.DecisionAction != ApprovalOptionApprove {
			return fmt.Errorf("lease option has invalid decision")
		}
		if !reusable {
			return fmt.Errorf("lease option has no reusable authority")
		}
	case ApprovalOptionRedacted:
		if o.Scope != "" || o.DecisionAction != ApprovalOptionRedact {
			return fmt.Errorf("redaction option has invalid scope or decision")
		}
		if o.Rung != ApprovalRungRedacted {
			return fmt.Errorf("redaction option has invalid rung %q", o.Rung)
		}
		if reusable {
			return fmt.Errorf("redaction option contains reusable authority")
		}
	case ApprovalOptionTracked:
		if o.Scope != "" || o.DecisionAction != ApprovalOptionTrack || o.Rung != ApprovalRungTracked {
			return fmt.Errorf("tracked option has invalid scope, decision, or rung")
		}
		if reusable {
			return fmt.Errorf("tracked option contains reusable authority")
		}
	case ApprovalOptionQuiet:
		if o.Scope != "" || o.DecisionAction != ApprovalOptionApprove {
			return fmt.Errorf("quiet option has invalid scope or decision")
		}
		// The quiet slot is one row: the rest of this chat.
		if o.Rung != ApprovalRungChat {
			return fmt.Errorf("quiet option has invalid rung %q", o.Rung)
		}
		hasQuiet := false
		for _, delta := range o.Authority {
			if delta.Kind == AuthorityAskQuiet {
				hasQuiet = true
			}
			// A quiet title states one day or the rest of this chat, so it may only
			// carry authority bounded the same way.
			if delta.Grant != nil && !delta.Grant.TimeBounded() {
				return fmt.Errorf("quiet option carries standing %s authority behind chat-bounded copy", delta.Grant.Scope)
			}
		}
		if !hasQuiet {
			return fmt.Errorf("quiet option has no ask_quiet authority")
		}
	default:
		return fmt.Errorf("unknown option kind %q", o.Kind)
	}
	return nil
}

func (d ApprovalAuthorityDelta) validateFields() error {
	if d.ControlPlaneAccess != nil && d.Kind != AuthorityControlPlanePermit {
		return fmt.Errorf("control-plane binding requires current-action authority")
	}
	if d.ExecutionID != "" && ((d.Kind != AuthoritySocketPermit && d.Kind != AuthorityDirectIPPermit && d.Kind != AuthorityControlPlanePermit) || !d.PermitIdentity().Valid()) {
		return fmt.Errorf("execution identity is valid only on exact one-action authority")
	}

	for _, target := range d.Sockets {
		if err := target.Binding.ValidateShape(); err != nil {
			return err
		}
	}
	if d.Grant != nil {
		if err := ValidateElevatedEffects(d.Grant.ElevatedEffects); err != nil {
			return err
		}
	}
	if d.AskQuiet != nil {
		if err := ValidateElevatedEffects(d.AskQuiet.ElevatedEffects); err != nil {
			return err
		}
	}
	if len(d.CreateDirectories) != 0 {
		switch d.Kind {
		case AuthorityWriteRootChat:
			seen := make(map[string]bool, len(d.CreateDirectories))
			for _, dir := range d.CreateDirectories {
				if !filepath.IsAbs(dir.Path) || filepath.Clean(dir.Path) != dir.Path ||
					strings.TrimSpace(dir.ParentIdentity) == "" || !slices.Contains(d.WriteRoots, dir.Path) || seen[dir.Path] {
					return fmt.Errorf("directory creation must name an exact approved write root and its parent identity")
				}
				seen[dir.Path] = true
			}
		case AuthorityGenericGrant:
			if !d.hasGrant() || d.Grant.Predicate.Category != ApprovalGrantCategoryPath ||
				d.Grant.Predicate.Path == nil || d.Grant.Predicate.Path.Access != pathgrant.AccessWrite {
				return fmt.Errorf("generic grant creation requires a write path predicate")
			}
			roots := []string{d.Grant.Predicate.Path.Path}
			seen := make(map[string]bool, len(d.CreateDirectories))
			for _, entry := range d.CreateDirectories {
				hasParent := strings.TrimSpace(entry.ParentIdentity) != "" || seen[filepath.Dir(entry.Path)]
				if !filepath.IsAbs(entry.Path) || filepath.Clean(entry.Path) != entry.Path ||
					!hasParent || !creationAuthorizedByRoots(entry, roots) || seen[entry.Path] {
					return fmt.Errorf("creation entry must be covered by an approved write root and bound to a parent identity")
				}
				seen[entry.Path] = true
			}
		default:
			return fmt.Errorf("authority %q cannot create filesystem entries", d.Kind)
		}
	}
	if d.Kind != AuthorityLocalListenChat && len(d.ListenPorts) != 0 {
		return fmt.Errorf("authority %q carries unrelated listen ports", d.Kind)
	}
	if d.Kind != AuthorityLoopbackConnectChat && len(d.ConnectPorts) != 0 {
		return fmt.Errorf("authority %q carries unrelated connect ports", d.Kind)
	}
	return nil
}

func (d ApprovalAuthorityDelta) validate() error {
	if err := d.validateFields(); err != nil {
		return err
	}
	switch d.Kind {
	case AuthorityCurrentAction:
		if d.hasGrant() || d.hasBoundaryFields() || d.TTLSeconds != 0 {
			return fmt.Errorf("current-action authority has unrelated fields")
		}
	case AuthorityGenericGrant:
		if !d.hasGrant() {
			return fmt.Errorf("generic grant is missing")
		}
		if d.ChatSessionID != "" || d.SessionID != "" || d.ToolCallID != "" || d.ActionDigest != "" || len(d.Sockets) != 0 || d.DirectIPLease != nil || len(d.WriteRoots) != 0 {
			return fmt.Errorf("generic grant has unrelated fields")
		}
		if p := d.Grant.Predicate.Path; p != nil {
			if d.Grant.Predicate.Category != ApprovalGrantCategoryPath || strings.TrimSpace(p.Path) == "" || !p.Access.Valid() {
				return fmt.Errorf("generic grant path predicate is invalid")
			}
		}
		if d.Grant.Predicate.Category == ApprovalGrantCategoryLocalPort {
			if d.Grant.Predicate.LocalPort == nil || !d.Grant.Predicate.LocalPort.Valid() {
				return fmt.Errorf("generic grant local_port predicate is invalid")
			}
		} else if d.Grant.Predicate.LocalPort != nil {
			return fmt.Errorf("generic grant local_port predicate is invalid")
		}
		if sock := d.Grant.Predicate.Socket; sock != nil {
			if (d.Grant.Predicate.Category != ApprovalGrantCategorySocketPath && d.Grant.Predicate.Category != ApprovalGrantCategorySocketCapability) || !sock.Valid() {
				return fmt.Errorf("generic grant socket predicate is invalid")
			}
		}
		if dip := d.Grant.Predicate.DirectIP; dip != nil {
			if d.Grant.Predicate.Category != ApprovalGrantCategoryDirectIP || !dip.Valid() {
				return fmt.Errorf("generic grant direct_ip predicate is invalid")
			}
		}
		if cp := d.Grant.Predicate.ControlPlane; cp != nil {
			if d.Grant.Predicate.Category != ApprovalGrantCategoryControlPlane || d.Grant.Scope != ApprovalGrantScopeOnce || !cp.Valid() {
				return fmt.Errorf("generic grant control_plane predicate is invalid")
			}
			if cp.NativeRead && (cp.Binding.Access != confine.AccessRead || d.Grant.Permit == nil || d.Grant.Permit.Identity.ExecutionID == "") {
				return fmt.Errorf("generic grant control_plane native read requires execution identity")
			}
		}
		if h := d.Grant.Predicate.Host; h != nil {
			if d.Grant.Predicate.Category != ApprovalGrantCategoryHost || !h.Valid() {
				return fmt.Errorf("generic grant host predicate is invalid")
			}
		}
		if d.Grant.Scope == ApprovalGrantScopeOnce {
			if d.Grant.Permit == nil || !d.Grant.Permit.Valid() {
				return fmt.Errorf("once grant requires a valid permit binding")
			}
			if d.Grant.Predicate.Category == ApprovalGrantCategoryDirectIP &&
				(strings.TrimSpace(d.Grant.Permit.RequestDigest) == "" || strings.TrimSpace(d.Grant.Permit.ConfinementDigest) == "") {
				return fmt.Errorf("direct-IP once grant requires request and confinement digests")
			}
		} else if d.Grant.Permit != nil {
			return fmt.Errorf("permit binding is valid only on once grants")
		}
	case AuthoritySocketPermit, AuthoritySocketChat:
		if strings.TrimSpace(d.ActionDigest) == "" || len(d.Sockets) == 0 {
			return fmt.Errorf("socket authority is incomplete")
		}
		if d.Kind == AuthoritySocketPermit {
			if d.hasGrant() || strings.TrimSpace(d.SessionID) == "" || strings.TrimSpace(d.ToolCallID) == "" || d.DirectIPLease != nil || len(d.WriteRoots) != 0 || d.TTLSeconds != 0 {
				return fmt.Errorf("socket permit fields are invalid")
			}
		} else if !d.hasGrant() || strings.TrimSpace(d.ChatSession()) == "" || d.SessionID != "" || d.ToolCallID != "" || d.DirectIPLease != nil || len(d.WriteRoots) != 0 {
			return fmt.Errorf("socket chat fields are invalid")
		}
	case AuthorityDirectIPPermit, AuthorityDirectIPChat:
		if d.DirectIPLease == nil || !d.DirectIPLease.Complete() {
			return fmt.Errorf("direct-IP authority is incomplete")
		}
		if d.Kind == AuthorityDirectIPPermit {
			if d.hasGrant() || strings.TrimSpace(d.SessionID) == "" || strings.TrimSpace(d.ToolCallID) == "" || d.ActionDigest != d.DirectIPLease.ActionDigest || d.ChatSessionID != "" || len(d.Sockets) != 0 || len(d.WriteRoots) != 0 || d.TTLSeconds != 0 {
				return fmt.Errorf("direct-IP permit fields are invalid")
			}
		} else if !d.hasGrant() || strings.TrimSpace(d.ChatSession()) == "" || d.SessionID != "" || d.ToolCallID != "" || d.ActionDigest != "" || len(d.Sockets) != 0 || len(d.WriteRoots) != 0 {
			return fmt.Errorf("direct-IP chat fields are invalid")
		}
	case AuthorityControlPlanePermit:
		if d.ControlPlaneAccess == nil || !d.ControlPlaneAccess.Binding.ReviewComplete() ||
			!d.PermitIdentity().Valid() || strings.TrimSpace(d.ActionDigest) == "" ||
			(d.ControlPlaneAccess.NativeRead && (d.ControlPlaneAccess.Binding.Access != confine.AccessRead || d.ExecutionID == "")) {
			return fmt.Errorf("control-plane permit is incomplete")
		}
		if d.hasGrant() || d.ChatSessionID != "" || d.DirectIPLease != nil || len(d.Sockets) != 0 ||
			len(d.WriteRoots) != 0 || len(d.ReadPaths) != 0 || len(d.ListenPorts) != 0 ||
			len(d.ConnectPorts) != 0 || d.AskQuiet != nil || d.GrantedPath != nil || d.TrustDestination != nil || d.TTLSeconds != 0 {
			return fmt.Errorf("control-plane permit contains unrelated authority")
		}
	case AuthorityWriteRootChat:
		if !d.hasGrant() ||
			strings.TrimSpace(d.ChatSession()) == "" || len(d.WriteRoots) == 0 {
			return fmt.Errorf("write-root authority is incomplete")
		}
		if d.SessionID != "" || d.ToolCallID != "" || d.ActionDigest != "" || len(d.Sockets) != 0 || d.DirectIPLease != nil || len(d.ReadPaths) != 0 {
			return fmt.Errorf("write-root authority has unrelated fields")
		}
	case AuthorityReadPathChat:
		if !d.hasGrant() ||
			strings.TrimSpace(d.ChatSession()) == "" || len(d.ReadPaths) == 0 {
			return fmt.Errorf("read-path authority is incomplete")
		}
		if d.SessionID != "" || d.ToolCallID != "" || d.ActionDigest != "" || len(d.Sockets) != 0 || d.DirectIPLease != nil || d.TTLSeconds != 0 || len(d.WriteRoots) != 0 {
			return fmt.Errorf("read-path authority has unrelated fields")
		}
	case AuthorityLocalListenChat:
		if !d.hasGrant() || strings.TrimSpace(d.ChatSession()) == "" {
			return fmt.Errorf("local-listen authority is incomplete")
		}
		if d.SessionID != "" || d.ToolCallID != "" || d.ActionDigest != "" || len(d.Sockets) != 0 ||
			len(d.WriteRoots) != 0 || d.DirectIPLease != nil {
			return fmt.Errorf("local-listen authority has unrelated fields")
		}
		for _, port := range d.ListenPorts {
			if port == 0 {
				return fmt.Errorf("local-listen authority names port 0")
			}
		}
	case AuthorityLoopbackConnectChat:
		if !d.hasGrant() || strings.TrimSpace(d.ChatSession()) == "" {
			return fmt.Errorf("loopback-connect authority is incomplete")
		}
		if d.SessionID != "" || d.ToolCallID != "" || d.ActionDigest != "" || len(d.Sockets) != 0 ||
			len(d.WriteRoots) != 0 || d.DirectIPLease != nil || len(d.ListenPorts) != 0 {
			return fmt.Errorf("loopback-connect authority has unrelated fields")
		}
		for _, port := range d.ConnectPorts {
			if port == 0 {
				return fmt.Errorf("loopback-connect authority names port 0")
			}
		}
	case AuthorityGrantedPath:
		if d.GrantedPath == nil || strings.TrimSpace(d.GrantedPath.Path) == "" ||
			!filepath.IsAbs(d.GrantedPath.Path) || !d.GrantedPath.Access.Valid() {
			return fmt.Errorf("granted-path authority needs an absolute path")
		}
		if !d.hasGrant() || strings.TrimSpace(d.ChatSession()) == "" {
			return fmt.Errorf("granted-path authority is incomplete")
		}
		if d.SessionID != "" || d.ToolCallID != "" || d.ActionDigest != "" ||
			len(d.Sockets) != 0 || d.DirectIPLease != nil || len(d.WriteRoots) != 0 {
			return fmt.Errorf("granted-path authority has unrelated fields")
		}
	case AuthorityTrustDestination:
		if d.TrustDestination == nil || strings.TrimSpace(d.TrustDestination.ProviderID) == "" ||
			strings.TrimSpace(d.TrustDestination.DestinationID) == "" || strings.TrimSpace(d.TrustDestination.Label) == "" {
			return fmt.Errorf("trust-destination authority is incomplete")
		}
		if !d.hasGrant() || d.hasBoundaryFields() || d.GrantedPath != nil || d.AskQuiet != nil || d.TTLSeconds != 0 {
			return fmt.Errorf("trust-destination authority has unrelated fields")
		}
	case AuthorityAskQuiet:
		if d.AskQuiet == nil || strings.TrimSpace(d.AskQuiet.ID) == "" ||
			strings.TrimSpace(d.AskQuiet.Key) == "" || strings.TrimSpace(d.AskQuiet.Label) == "" {
			return fmt.Errorf("ask-quiet authority is incomplete")
		}
		if strings.TrimSpace(d.ChatSessionID) == "" {
			return fmt.Errorf("ask-quiet authority needs a chat session")
		}
		if d.hasGrant() || d.SessionID != "" || d.ToolCallID != "" || d.ActionDigest != "" ||
			len(d.Sockets) != 0 || d.DirectIPLease != nil || len(d.WriteRoots) != 0 || d.GrantedPath != nil {
			return fmt.Errorf("ask-quiet authority has unrelated fields")
		}
		if d.TTLSeconds < 0 {
			return fmt.Errorf("ask-quiet authority has invalid ttl")
		}
	default:
		return fmt.Errorf("unknown authority delta %q", d.Kind)
	}
	return nil
}

func (d ApprovalAuthorityDelta) hasGrant() bool {
	return d.Grant != nil && strings.TrimSpace(d.Grant.ID) != ""
}

func (d ApprovalAuthorityDelta) hasBoundaryFields() bool {
	return d.ChatSessionID != "" || d.SessionID != "" || d.ToolCallID != "" ||
		d.ActionDigest != "" || len(d.Sockets) != 0 || d.DirectIPLease != nil || len(d.WriteRoots) != 0 ||
		len(d.ListenPorts) != 0 || len(d.ConnectPorts) != 0
}

// validatePathSubjects enforces I9 on path_access plans and any plan carrying path_subjects:
// every subject path is canonical and <= 1023 bytes, every create entry stays within the
// subject's own missing parents, and every option's path-grant templates match the subjects' access.
func (p *ApprovalPlan) validatePathSubjects() error {
	if len(p.PathSubjects) == 0 {
		if p.Subject.Kind == ApprovalSubjectPathAccess {
			return fmt.Errorf("path_access plan requires at least one path subject")
		}
		return nil
	}
	for i, subj := range p.PathSubjects {
		canon := pathgrant.Canonical(subj.Path)
		if canon == "" || canon != subj.Path || filepath.Clean(subj.Path) != subj.Path {
			return fmt.Errorf("path subject %d %q is not canonical", i, subj.Path)
		}
		if len(subj.Path) > pathgrant.MaxCanonicalPathBytes {
			return fmt.Errorf("path subject %d exceeds %d bytes", i, pathgrant.MaxCanonicalPathBytes)
		}
		if !subj.Access.Valid() {
			return fmt.Errorf("path subject %d has invalid access %q", i, subj.Access)
		}
		for _, entry := range subj.Create {
			entryCanon := pathgrant.Canonical(entry)
			if entryCanon == "" || entryCanon != entry || len(entry) > pathgrant.MaxCanonicalPathBytes || !confine.PathAtOrUnder(subj.Path, entry) {
				return fmt.Errorf("path subject %d create entry %q is outside requested path", i, entry)
			}
		}
	}
	for _, option := range p.Options {
		if option.Disabled || option.Kind == ApprovalOptionCurrentAction || option.Kind == ApprovalOptionQuiet {
			continue
		}
		subjIdx := 0
		for _, delta := range option.Authority {
			if delta.Kind != AuthorityGenericGrant || delta.Grant == nil || delta.Grant.Predicate.Path == nil {
				continue
			}
			if subjIdx >= len(p.PathSubjects) {
				return fmt.Errorf("option %q has more path templates than path subjects", option.ID)
			}
			subj := p.PathSubjects[subjIdx]
			if delta.Grant.Predicate.Path.Access != subj.Access {
				return fmt.Errorf("option %q path template access %q differs from subject %d access %q",
					option.ID, delta.Grant.Predicate.Path.Access, subjIdx, subj.Access)
			}
			for _, dir := range delta.CreateDirectories {
				if !slices.Contains(subj.Create, dir.Path) || !confine.PathAtOrUnder(subj.Path, dir.Path) {
					return fmt.Errorf("option %q creation entry %q is outside subject %d missing parents",
						option.ID, dir.Path, subjIdx)
				}
			}
			subjIdx++
		}
		if option.Kind == ApprovalOptionLease && subjIdx != len(p.PathSubjects) {
			return fmt.Errorf("option %q has %d path templates, want %d", option.ID, subjIdx, len(p.PathSubjects))
		}
	}
	return nil
}

func creationAuthorizedByRoots(entry ApprovedWriteRootCreation, roots []string) bool {
	for _, root := range roots {
		if confine.PathAtOrUnder(entry.Path, root) {
			return true
		}
		if !entry.File && confine.PathAtOrUnder(root, entry.Path) {
			return true
		}
	}
	return false
}
