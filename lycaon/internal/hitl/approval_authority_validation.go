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
		case AuthorityGrant:
			if delta.Grant == nil || delta.Grant.Scope != ApprovalGrantScopeOnce {
				reusable = true
			}
		case AuthorityTrustDestination:
			reusable = true
		case AuthorityCurrentAction, AuthorityAskQuiet:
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
		if d.Kind != AuthorityGrant {
			return fmt.Errorf("authority %q cannot create a write-root directory", d.Kind)
		}
		if !d.hasGrant() || d.Grant.Predicate.Category != ApprovalGrantCategoryPath ||
			d.Grant.Predicate.Path == nil || d.Grant.Predicate.Path.Access != pathgrant.AccessWrite {
			return fmt.Errorf("grant directory creation requires a write path predicate")
		}
		seen := make(map[string]bool, len(d.CreateDirectories))
		for _, dir := range d.CreateDirectories {
			if !filepath.IsAbs(dir.Path) || filepath.Clean(dir.Path) != dir.Path ||
				strings.TrimSpace(dir.ParentIdentity) == "" || dir.Path != d.Grant.Predicate.Path.Path || seen[dir.Path] {
				return fmt.Errorf("directory creation must name an exact approved write root and its parent identity")
			}
			seen[dir.Path] = true
		}
	}
	return nil
}

func (d ApprovalAuthorityDelta) validate() error {
	if err := d.validateFields(); err != nil {
		return err
	}
	switch d.Kind {
	case AuthorityCurrentAction:
		if d.hasGrant() || d.ChatSessionID != "" || d.AskQuiet != nil || d.TrustDestination != nil || d.TTLSeconds != 0 {
			return fmt.Errorf("current-action authority has unrelated fields")
		}
	case AuthorityGrant:
		if !d.hasGrant() {
			return fmt.Errorf("grant is missing")
		}
		if d.ChatSessionID != "" || d.AskQuiet != nil || d.TrustDestination != nil {
			return fmt.Errorf("grant has unrelated fields")
		}
		if p := d.Grant.Predicate.Path; p != nil {
			if d.Grant.Predicate.Category != ApprovalGrantCategoryPath || strings.TrimSpace(p.Path) == "" || !filepath.IsAbs(p.Path) || !p.Access.Valid() {
				return fmt.Errorf("grant path predicate is invalid")
			}
		}
		if lp := d.Grant.Predicate.LocalPort; lp != nil {
			if d.Grant.Predicate.Category != ApprovalGrantCategoryLocalPort || !lp.Valid() {
				return fmt.Errorf("grant local_port predicate is invalid")
			}
		}
		if sock := d.Grant.Predicate.Socket; sock != nil {
			if (d.Grant.Predicate.Category != ApprovalGrantCategorySocketPath && d.Grant.Predicate.Category != ApprovalGrantCategorySocketCapability) || !sock.Valid() {
				return fmt.Errorf("grant socket predicate is invalid")
			}
		}
		if dip := d.Grant.Predicate.DirectIP; dip != nil {
			if d.Grant.Predicate.Category != ApprovalGrantCategoryDirectIP || !dip.Valid() {
				return fmt.Errorf("grant direct_ip predicate is invalid")
			}
		}
		if cp := d.Grant.Predicate.ControlPlane; cp != nil {
			if d.Grant.Predicate.Category != ApprovalGrantCategoryControlPlane || d.Grant.Scope != ApprovalGrantScopeOnce || !cp.Valid() {
				return fmt.Errorf("grant control_plane predicate is invalid")
			}
			if cp.NativeRead && (cp.Binding.Access != confine.AccessRead || d.Grant.Permit == nil || d.Grant.Permit.Identity.ExecutionID == "") {
				return fmt.Errorf("grant control_plane native read requires execution identity")
			}
		}
		if h := d.Grant.Predicate.Host; h != nil {
			if d.Grant.Predicate.Category != ApprovalGrantCategoryHost || !h.Valid() {
				return fmt.Errorf("grant host predicate is invalid")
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
	case AuthorityTrustDestination:
		if d.TrustDestination == nil || strings.TrimSpace(d.TrustDestination.ProviderID) == "" ||
			strings.TrimSpace(d.TrustDestination.DestinationID) == "" || strings.TrimSpace(d.TrustDestination.Label) == "" {
			return fmt.Errorf("trust-destination authority is incomplete")
		}
		if !d.hasGrant() || d.ChatSessionID != "" || d.AskQuiet != nil || d.TTLSeconds != 0 {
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
		if d.hasGrant() || d.TrustDestination != nil {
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

// approvalDirectoryScopes preserves host candidate order before ladder sorting.
func approvalDirectoryScopes(options []ApprovalOption) []string {
	var paths []string
	for _, option := range options {
		if option.DirectoryScope != "" && !slices.Contains(paths, option.DirectoryScope) {
			paths = append(paths, option.DirectoryScope)
		}
	}
	return paths
}

// validateDirectoryScopes binds every presentation candidate to its exact offered authority.
func (p *ApprovalPlan) validateDirectoryScopes() error {
	for index, path := range p.DirectoryScopes {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || (index > 0 && !confine.PathStrictlyUnder(p.DirectoryScopes[index-1], path)) {
			return fmt.Errorf("directory scopes must be canonical ancestors")
		}
	}
	for _, option := range p.Options {
		if option.DirectoryScope == "" {
			continue
		}
		if !slices.Contains(p.DirectoryScopes, option.DirectoryScope) {
			return fmt.Errorf("option %q names an unoffered directory", option.ID)
		}
		bound := false
		for _, delta := range option.Authority {
			if delta.Grant != nil && delta.Grant.Predicate.Path == nil {
				return fmt.Errorf("option %q directory lease has no path authority", option.ID)
			}
			if access := directoryLeasePath(delta.Grant); access != nil {
				if !access.Tree || access.Access != pathgrant.AccessRead || access.Path != option.DirectoryScope {
					return fmt.Errorf("option %q directory differs from its authority", option.ID)
				}
				if delta.Kind == AuthorityGrant {
					bound = true
				}
			}
		}
		if !bound {
			return fmt.Errorf("option %q directory differs from its authority", option.ID)
		}
	}
	return nil
}

// validateGrantSubject checks that a grant delta's subject matches the plan's subject.
func (p ApprovalPlan) validateGrantSubject(delta ApprovalAuthorityDelta) error {
	if delta.Kind != AuthorityGrant || delta.Grant == nil {
		return nil
	}
	pred := delta.Grant.Predicate
	switch p.Subject.Kind {
	case ApprovalSubjectSocketSet:
		switch pred.Category {
		case ApprovalGrantCategorySocketPath, ApprovalGrantCategorySocketCapability:
			if pred.Socket == nil || !pred.Socket.Valid() {
				return fmt.Errorf("grant category %q has invalid socket predicate for socket_set subject", pred.Category)
			}
		case ApprovalGrantCategoryPath:
			if pred.Path == nil || pred.Path.Access != pathgrant.AccessWrite {
				return fmt.Errorf("grant category %q must be a write path on socket_set subject", pred.Category)
			}
		case ApprovalGrantCategoryDirectIP:
			if pred.DirectIP == nil || !pred.DirectIP.Valid() {
				return fmt.Errorf("grant category %q has invalid direct_ip predicate for socket_set subject", pred.Category)
			}
		case ApprovalGrantCategoryHost, ApprovalGrantCategoryEgressCommand, ApprovalGrantCategoryActionSet:
		default:
			return fmt.Errorf("grant category %q does not match socket_set subject", pred.Category)
		}
	case ApprovalSubjectDirectIP:
		switch pred.Category {
		case ApprovalGrantCategoryDirectIP:
			if pred.DirectIP == nil || !pred.DirectIP.Valid() {
				return fmt.Errorf("grant category %q has invalid direct_ip predicate for direct_ip subject", pred.Category)
			}
		case ApprovalGrantCategoryHost, ApprovalGrantCategoryEgressCommand, ApprovalGrantCategoryActionSet:
		default:
			return fmt.Errorf("grant category %q does not match direct_ip subject", pred.Category)
		}
	case ApprovalSubjectLocalPort:
		if pred.Category != ApprovalGrantCategoryLocalPort || pred.LocalPort == nil || !pred.LocalPort.Valid() {
			return fmt.Errorf("grant category %q does not match local_port subject", pred.Category)
		}
	case ApprovalSubjectWriteRootSet:
		validPath := pred.Category == ApprovalGrantCategoryPath && pred.Path != nil && pred.Path.Access == pathgrant.AccessWrite
		validCP := pred.Category == ApprovalGrantCategoryControlPlane && pred.ControlPlane != nil && pred.ControlPlane.Binding.Access == confine.AccessWrite
		if !validPath && !validCP {
			return fmt.Errorf("grant category %q does not match write_root_set subject", pred.Category)
		}
	case ApprovalSubjectReadPathSet:
		validPath := pred.Category == ApprovalGrantCategoryPath && pred.Path != nil && pred.Path.Access.Permits(pathgrant.AccessRead)
		validCP := pred.Category == ApprovalGrantCategoryControlPlane && pred.ControlPlane != nil && pred.ControlPlane.Binding.Access == confine.AccessRead
		if !validPath && !validCP {
			return fmt.Errorf("grant category %q does not match read_path_set subject", pred.Category)
		}
	case ApprovalSubjectDestinationSet:
		if pred.Category != ApprovalGrantCategoryHost && pred.Category != ApprovalGrantCategoryEgressCommand && pred.Category != ApprovalGrantCategoryActionSet {
			return fmt.Errorf("grant category %q does not match destination_set subject", pred.Category)
		}
	case ApprovalSubjectPackageSet:
		if pred.Category != ApprovalGrantCategoryPackageCoordinate && pred.Category != ApprovalGrantCategoryActionSet {
			return fmt.Errorf("grant category %q does not match package_set subject", pred.Category)
		}
	case ApprovalSubjectSecret:
		if pred.Category != ApprovalGrantCategorySecret && pred.Category != ApprovalGrantCategorySecretRedact && pred.Category != ApprovalGrantCategoryLocalPort {
			return fmt.Errorf("grant category %q does not match secret subject", pred.Category)
		}
	case ApprovalSubjectProcessControl, ApprovalSubjectCredentialStore, ApprovalSubjectHostExecution:
		if pred.Category != ApprovalGrantCategoryExecutionCapability && pred.Category != ApprovalGrantCategoryActionSet {
			return fmt.Errorf("grant category %q does not match %s subject", pred.Category, p.Subject.Kind)
		}
	case ApprovalSubjectActionSet:
		return p.validateActionSetGrantSubject(pred)
	case ApprovalSubjectAction:
		switch pred.Category {
		case ApprovalGrantCategorySocketPath, ApprovalGrantCategorySocketCapability,
			ApprovalGrantCategoryDirectIP, ApprovalGrantCategoryControlPlane,
			ApprovalGrantCategoryLocalPort, ApprovalGrantCategorySecret, ApprovalGrantCategorySecretRedact:
			return fmt.Errorf("grant category %q does not match action subject", pred.Category)
		}
	}
	return nil
}

func (p ApprovalPlan) validateActionSetGrantSubject(pred ApprovalGrantPredicate) error {
	hasTarget := func(kinds ...string) bool {
		for _, target := range p.Subject.Targets {
			if slices.Contains(kinds, target.Kind) {
				return true
			}
		}
		return false
	}
	switch pred.Category {
	case ApprovalGrantCategorySocketPath, ApprovalGrantCategorySocketCapability:
		if !hasTarget("socket") {
			return fmt.Errorf("socket grant has no socket target in action_set")
		}
	case ApprovalGrantCategoryDirectIP:
		if !hasTarget("direct_ip") {
			return fmt.Errorf("direct_ip grant has no direct_ip target in action_set")
		}
	case ApprovalGrantCategoryLocalPort:
		if !hasTarget("local_port", "local_listen", "loopback_connect") {
			return fmt.Errorf("local_port grant has no local port target in action_set")
		}
	case ApprovalGrantCategoryControlPlane:
		if pred.ControlPlane == nil || !hasTarget("control_plane_"+string(pred.ControlPlane.Binding.Access)) {
			return fmt.Errorf("control_plane grant has no matching target in action_set")
		}
	case ApprovalGrantCategorySecret, ApprovalGrantCategorySecretRedact:
		if !hasTarget("secret") {
			return fmt.Errorf("secret grant has no secret target in action_set")
		}
	}
	return nil
}

func directoryLeasePath(grant *ApprovalGrant) *GrantedPathDelta {
	if grant == nil {
		return nil
	}
	return grant.Predicate.Path
}
