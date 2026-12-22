package hitl

import (
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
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
		if !delta.Kind.Valid() {
			return fmt.Errorf("unknown authority delta %q", delta.Kind)
		}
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
			return fmt.Errorf("authority %q cannot create filesystem entries", d.Kind)
		}
		if !d.hasGrant() || d.Grant.Predicate.Category != ApprovalGrantCategoryPath ||
			d.Grant.Predicate.Path == nil || d.Grant.Predicate.Path.Access != pathgrant.AccessWrite {
			return fmt.Errorf("grant creation requires a write path predicate")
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
	}
	if len(d.CheckedPathIdentities) != 0 || d.RequireCheckedPathIdentity {
		if d.Kind != AuthorityGrant || !d.hasGrant() || d.Grant.Predicate.Category != ApprovalGrantCategoryPath || d.Grant.Predicate.Path == nil {
			return fmt.Errorf("checked path identities require a path grant predicate")
		}
		for path, identity := range d.CheckedPathIdentities {
			if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.TrimSpace(identity) == "" {
				return fmt.Errorf("checked path identity entry is invalid")
			}
		}
	}
	return nil
}

func (d ApprovalAuthorityDelta) validate() error {
	if !d.Kind.Valid() {
		return fmt.Errorf("unknown authority delta %q", d.Kind)
	}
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
			if d.Grant.Predicate.Category != ApprovalGrantCategoryPath || strings.TrimSpace(p.Path) == "" || !validGrantPath(p.Path) || !p.Access.Valid() {
				return fmt.Errorf("grant path predicate is invalid")
			}
		}
		if d.Grant.Predicate.Category == ApprovalGrantCategoryLocalPort {
			if d.Grant.Predicate.LocalPort == nil || !d.Grant.Predicate.LocalPort.Valid() {
				return fmt.Errorf("grant local_port predicate is invalid")
			}
		} else if d.Grant.Predicate.LocalPort != nil {
			return fmt.Errorf("grant local_port predicate is invalid")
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

func validGrantPath(path string) bool {
	if filepath.IsAbs(path) {
		return true
	}
	if quoted, ok := strings.CutPrefix(path, "Bytes "); ok {
		if unquoted, err := strconv.Unquote(quoted); err == nil {
			return filepath.IsAbs(unquoted)
		}
	}
	return false
}

func isStructurallyCanonicalPath(path string) bool {
	if path == "" || strings.TrimSpace(path) != path || strings.ContainsRune(path, 0) {
		return false
	}
	return filepath.IsAbs(path) && filepath.Clean(path) == path
}

// validatePathSubjects enforces I9 on path_access plans and any plan carrying path_subjects:
// every subject path is canonical and <= 1023 bytes, every create entry stays within the
// subject's own missing parents, and every option's path-grant templates match the subjects' access.
// When checkLiveFS is false (reloading a previously validated stored plan), structural
// canonicality remains strict while live filesystem resolution is deferred to submission-time
// revalidation so post-offer permission, deletion, or symlink changes produce typed recovery errors
// and do not block dismissal or selecting a still-bound accessible ancestor.
func (p *ApprovalPlan) validatePathSubjects(checkLiveFS bool) error {
	if len(p.PathSubjects) == 0 {
		if p.Subject.Kind == ApprovalSubjectPathAccess {
			return fmt.Errorf("path_access plan requires at least one path subject")
		}
		return nil
	}
	for i, subj := range p.PathSubjects {
		if !isStructurallyCanonicalPath(subj.Path) {
			return fmt.Errorf("path subject %d %q is not canonical", i, subj.Path)
		}
		if len(subj.Path) > pathgrant.MaxCanonicalPathBytes {
			return fmt.Errorf("path subject %d exceeds %d bytes", i, pathgrant.MaxCanonicalPathBytes)
		}
		if checkLiveFS {
			canon := pathgrant.Canonical(subj.Path)
			if canon == "" || canon != subj.Path {
				return fmt.Errorf("path subject %d %q is not canonical", i, subj.Path)
			}
		}
		if !subj.Access.Valid() {
			return fmt.Errorf("path subject %d has invalid access %q", i, subj.Access)
		}
		for _, entry := range subj.Create {
			if !isStructurallyCanonicalPath(entry) || len(entry) > pathgrant.MaxCanonicalPathBytes || !confine.PathAtOrUnder(subj.Path, entry) {
				return fmt.Errorf("path subject %d create entry %q is outside requested path", i, entry)
			}
			if checkLiveFS {
				entryCanon := pathgrant.Canonical(entry)
				if entryCanon == "" || entryCanon != entry {
					return fmt.Errorf("path subject %d create entry %q is outside requested path", i, entry)
				}
			}
		}
	}
	for _, option := range p.Options {
		if option.Disabled || option.Kind == ApprovalOptionCurrentAction || option.Kind == ApprovalOptionQuiet {
			continue
		}
		subjIdx := 0
		for _, delta := range option.Authority {
			if delta.Kind != AuthorityGrant || delta.Grant == nil || delta.Grant.Predicate.Path == nil {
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

// validateGrantSubject checks that a grant delta's subject matches the plan's subject.
func (p ApprovalPlan) validateGrantSubject(option ApprovalOption, delta ApprovalAuthorityDelta) error {
	if delta.Kind != AuthorityGrant || delta.Grant == nil {
		return nil
	}
	pred := delta.Grant.Predicate
	if pred.Category == "" && pred.Path == nil && pred.LocalPort == nil && pred.Socket == nil && pred.DirectIP == nil && pred.ControlPlane == nil && pred.Host == nil {
		return nil
	}
	// Typed subject predicates must always match a compatible plan subject.
	if err := p.validateTypedGrantPredicate(pred); err != nil {
		return err
	}
	// Absorbed secondary-group options (GroupAlsoAllow) may carry an absorbed
	// non-typed grant alongside the primary permit.
	if option.Group == GroupAlsoAllow {
		return nil
	}
	switch p.Subject.Kind {
	case ApprovalSubjectPathAccess:
		validPath := pred.Category == ApprovalGrantCategoryPath && pred.Path != nil && pred.Path.Access.Valid()
		validCP := pred.Category == ApprovalGrantCategoryControlPlane && pred.ControlPlane != nil
		if !validPath && !validCP {
			return fmt.Errorf("grant category %q does not match path_access subject", pred.Category)
		}
	case ApprovalSubjectLocalPort:
		if pred.Category != ApprovalGrantCategoryLocalPort || pred.LocalPort == nil || !pred.LocalPort.Valid() {
			return fmt.Errorf("grant category %q does not match local_port subject", pred.Category)
		}
	default:
		// validateTypedGrantPredicate already bound the other subjects.
	}
	return nil
}

func (p ApprovalPlan) validateTypedGrantPredicate(pred ApprovalGrantPredicate) error {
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
		if p.Subject.Kind == ApprovalSubjectSocketSet {
			return nil
		}
		if p.Subject.Kind == ApprovalSubjectActionSet && hasTarget("socket") {
			return nil
		}
		return fmt.Errorf("socket grant does not match %s subject", p.Subject.Kind)
	case ApprovalGrantCategoryDirectIP:
		if p.Subject.Kind == ApprovalSubjectDirectIP || p.Subject.Kind == ApprovalSubjectSocketSet {
			return nil
		}
		if p.Subject.Kind == ApprovalSubjectActionSet && hasTarget("direct_ip") {
			return nil
		}
		return fmt.Errorf("direct_ip grant does not match %s subject", p.Subject.Kind)
	case ApprovalGrantCategoryLocalPort:
		if p.Subject.Kind == ApprovalSubjectLocalPort || p.Subject.Kind == ApprovalSubjectSecret {
			return nil
		}
		if p.Subject.Kind == ApprovalSubjectActionSet && hasTarget("local_port", "local_listen", "loopback_connect") {
			return nil
		}
		return fmt.Errorf("local_port grant does not match %s subject", p.Subject.Kind)
	case ApprovalGrantCategoryControlPlane:
		if pred.ControlPlane == nil {
			return fmt.Errorf("control_plane grant is missing predicate")
		}
		if p.Subject.Kind == ApprovalSubjectPathAccess && slices.ContainsFunc(p.PathSubjects, func(subj ApprovalPathSubject) bool {
			return string(subj.Access) == string(pred.ControlPlane.Binding.Access)
		}) {
			return nil
		}
		if p.Subject.Kind == ApprovalSubjectActionSet && hasTarget("control_plane_"+string(pred.ControlPlane.Binding.Access)) {
			return nil
		}
		return fmt.Errorf("control_plane grant does not match %s subject", p.Subject.Kind)
	case ApprovalGrantCategorySecret, ApprovalGrantCategorySecretRedact:
		if p.Subject.Kind == ApprovalSubjectSecret {
			return nil
		}
		if p.Subject.Kind == ApprovalSubjectActionSet && hasTarget("secret") {
			return nil
		}
		return fmt.Errorf("secret grant does not match %s subject", p.Subject.Kind)
	}
	return nil
}
