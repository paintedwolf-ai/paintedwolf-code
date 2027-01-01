package settings

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/ingestion"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/scopedstore"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/socketref"
)

// sessionGrants stores explicit chat leases and one-use permits until the chat is disposed.
type sessionGrants struct {
	mu           sync.Mutex
	bySession    scopedstore.Map[map[string]hitl.ApprovalGrant]
	byID         map[string]string
	once         scopedstore.LRU[*onceGrantSlot]
	socketLeases map[string][]*socketref.Lease
	expiry       *time.Timer
	closed       bool
}

func newSessionGrants() *sessionGrants { return &sessionGrants{} }

func (s *sessionGrants) put(grant hitl.ApprovalGrant) bool {
	sessionID := strings.TrimSpace(grant.ChatSessionID)
	if sessionID == "" || strings.TrimSpace(grant.ID) == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	set, ok := s.bySession.Load(sessionID)
	if !ok || set == nil {
		set = map[string]hitl.ApprovalGrant{}
	}
	if existing, exists := set[grant.ID]; exists && !existing.Unavailable && (existing.ExpiresAt == nil || existing.ExpiresAt.After(time.Now())) {
		return false
	}
	leases, ok := s.acquireChatSocketLeasesLocked(sessionID, set, grant)
	if !ok {
		return false
	}
	s.closeSocketLeasesLocked(grant.ID)
	if len(leases) > 0 {
		if s.socketLeases == nil {
			s.socketLeases = map[string][]*socketref.Lease{}
		}
		s.socketLeases[grant.ID] = leases
	}
	set[grant.ID] = copySecretGrant(grant)
	s.bySession.Store(sessionID, set)
	if s.byID == nil {
		s.byID = map[string]string{}
	}
	s.byID[grant.ID] = sessionID
	if len(s.byID) > 512 {
		for id, candidateSessionID := range s.byID {
			if _, active := s.bySession.Load(candidateSessionID); !active {
				delete(s.byID, id)
			}
		}
	}
	if len(leases) > 0 {
		s.scheduleSocketExpiryLocked()
	}
	return true
}

func (s *sessionGrants) matching(action hitl.ProposedAction, witness hitl.ApprovalGrantWitness) (hitl.ApprovalGrant, bool) {
	sessionID := action.Scope.ChatSession()
	if sessionID == "" {
		return hitl.ApprovalGrant{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	set, ok := s.bySession.Load(sessionID)
	if !ok {
		return hitl.ApprovalGrant{}, false
	}
	now := time.Now()
	for _, grant := range set {
		if grant.ExpiresAt != nil && !grant.ExpiresAt.After(now) {
			continue
		}
		if grant.Witness.Covers(witness) && grantMatchesAction(grant, action) {
			return grant, true
		}
	}
	return hitl.ApprovalGrant{}, false
}

// live returns the chat's unexpired grants and drops the expired ones from
// the set.
func (s *sessionGrants) live(sessionID string) []hitl.ApprovalGrant {
	if sessionID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	set, ok := s.bySession.Load(sessionID)
	if !ok {
		return nil
	}
	return s.liveLocked(sessionID, set, time.Now())
}

// liveAll returns every chat's unexpired grants.
func (s *sessionGrants) liveAll() []hitl.ApprovalGrant {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var out []hitl.ApprovalGrant
	for sessionID, set := range s.bySession.Snapshot() {
		out = append(out, s.liveLocked(sessionID, set, now)...)
	}
	return out
}

func (s *sessionGrants) liveLocked(sessionID string, set map[string]hitl.ApprovalGrant, now time.Time) []hitl.ApprovalGrant {
	out := make([]hitl.ApprovalGrant, 0, len(set))
	for id, grant := range set {
		if grant.ExpiresAt != nil && !grant.ExpiresAt.After(now) {
			s.closeSocketLeasesLocked(id)
			if len(grant.SocketTargets()) > 0 {
				grant.Unavailable = true
				set[id] = grant
				out = append(out, copySecretGrant(grant))
				continue
			}
			if grant.Predicate.Category == hitl.ApprovalGrantCategoryDirectIP {
				out = append(out, copySecretGrant(grant))
				continue
			}
			delete(set, id)
			delete(s.byID, id)
			continue
		}
		if grant.DirectoryIdentity != "" && grant.Predicate.Path != nil && !stillCreatedDirectory(grant.Predicate.Path.Path, grant.DirectoryIdentity) {
			delete(set, id)
			delete(s.byID, id)
			continue
		}
		out = append(out, copySecretGrant(grant))
	}
	s.bySession.Store(sessionID, set)
	return out
}

func stillCreatedDirectory(path, id string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	current, err := fspath.EntryIdentity(path)
	return err == nil && id == current
}

func (s *sessionGrants) hasExactActionSet(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	set, ok := s.bySession.Load(sessionID)
	if !ok {
		return false
	}
	for _, grant := range set {
		if len(grant.ExactActionSet) > 0 {
			return true
		}
	}
	return false
}

func (s *sessionGrants) revoke(id string) bool {
	return s.revokeInstalledBy(id, "")
}

func (s *sessionGrants) revokeInstalledBy(id, operationID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sessionID, ok := s.byID[id]
	if !ok {
		return false
	}
	set, ok := s.bySession.Load(sessionID)
	if ok {
		grant, exists := set[id]
		if !exists || (operationID != "" && grant.OwnerOperationID != operationID) {
			return false
		}
		delete(set, id)
		s.bySession.Store(sessionID, set)
	}
	delete(s.byID, id)
	s.closeSocketLeasesLocked(id)
	s.scheduleSocketExpiryLocked()
	return true
}

func (s *sessionGrants) forget(sessionID string) {
	if sessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if set, ok := s.bySession.Load(sessionID); ok {
		for id := range set {
			delete(s.byID, id)
			s.closeSocketLeasesLocked(id)
		}
	}
	s.bySession.Delete(sessionID)
	s.scheduleSocketExpiryLocked()
	s.releaseOnceLocked(sessionID, "")
}

func grantMatchesAction(grant hitl.ApprovalGrant, action hitl.ProposedAction) bool {
	if spec, ok := hitl.ApprovalGrantCategorySpecFor(grant.Predicate.Category); ok && spec.TypedOverlayMatcher {
		// Typed overlays match through their own cover functions.
		return false
	}
	if grant.Scope == hitl.ApprovalGrantScopeProject || grant.Scope == hitl.ApprovalGrantScopeDevice {
		if !grant.AppliesInProject(action.Scope.ProjectID) {
			return false
		}
	} else if strings.TrimSpace(grant.ProjectID) != strings.TrimSpace(action.Scope.ProjectID) {
		return false
	}
	if len(grant.ExactActionSet) > 0 {
		key := hitl.GrantKey(action).String()
		if key == "" {
			return false
		}
		return slices.Contains(grant.ExactActionSet, key) || slices.Contains(grant.ExactActionSet, hitl.ExactApprovalKey(action))
	}
	rule := ApprovalRule{Category: ApprovalCategory(grant.Predicate.Category), Pattern: grant.Predicate.Pattern, Effect: ApprovalEffectAsk}
	if rule.Category == ApprovalCategoryMCP {
		// Provider identity is literal in a grant.
		return ingestion.IsMCPToolName(action.Invocation.Tool) && action.Resources.ApprovalCategory == string(ApprovalCategoryMCP) &&
			strings.TrimSpace(action.Resources.ApprovalSubject) != "" && rule.Pattern == strings.TrimSpace(action.Resources.ApprovalSubject)
	}
	if rule.Category == ApprovalCategoryPath {
		return pathGrantCoversAction(grant, action)
	}
	if rule.Category == ApprovalCategoryTool {
		// An answer about a released tool meant the act that a row now stands for.
		return rule.Pattern != "" && (rule.Pattern == strings.TrimSpace(action.Invocation.Tool) || action.Invocation.Row.StandsFor(rule.Pattern))
	}
	if rule.Category == ApprovalCategoryCommand {
		return rule.Pattern == CommandTextFromActionArgs(action.Invocation.Args)
	}
	if grant.Predicate.Category == hitl.ApprovalGrantCategoryEgressCommand {
		// The command's mediated network: any host, this exact command text.
		return action.Invocation.Tool == hitl.NetworkEgressTool && strings.TrimSpace(action.Presentation.Command) != "" &&
			strings.TrimSpace(action.Presentation.Command) == strings.TrimSpace(rule.Pattern)
	}
	if grant.Predicate.Category == hitl.ApprovalGrantCategoryPackageCoordinate {
		return action.Execution.PackageExecution != nil && rule.Pattern != "" &&
			rule.Pattern == hitl.PackageCoordinatePattern(action.Execution.PackageExecution)
	}
	if rule.Category == ApprovalCategoryHost {
		if action.Invocation.Tool != hitl.NetworkEgressTool {
			return false
		}
		host, _ := action.Invocation.Args["host"].(string)
		subj := hitl.HostSubjectFromPattern(rule.Pattern)
		if grant.Predicate.Host != nil && grant.Predicate.Host.Valid() {
			subj = *grant.Predicate.Host
		}
		return subj.Matches(host, int(egressActionPort(action.Invocation.Args)), opaqueEgressAction(action.Invocation.Args))
	}
	return ruleMatches(rule, action)
}

// pathGrantCoversAction checks path grants through pathgrant.Covers.
func pathGrantCoversAction(grant hitl.ApprovalGrant, action hitl.ProposedAction) bool {
	if len(action.Invocation.Files) == 0 {
		return false
	}
	var pGrant pathgrant.Path
	if grant.Predicate.Path != nil {
		pGrant = *grant.Predicate.Path
		pGrant.Path = resolveGrantPath(pGrant.Path, grant.ProjectDir)
	} else {
		pGrant = pathgrant.Path{
			Path:   resolveGrantPath(grant.Predicate.Pattern, grant.ProjectDir),
			Access: pathgrant.AccessWrite,
			Tree:   false,
		}
	}
	if pGrant.Path == "" {
		return false
	}
	reqAccess := pathgrant.AccessWrite
	switch strings.TrimSpace(action.Invocation.Tool) {
	case "read", "grep", "glob", "ls", "read_path":
		reqAccess = pathgrant.AccessRead
	}
	files, root := action.Invocation.Files, action.Scope.ProjectDir
	if action.Invocation.ResolvedFiles != nil {
		if len(action.Invocation.ResolvedFiles) != len(files) {
			return false
		}
		files, root = action.Invocation.ResolvedFiles, ""
	}
	for _, file := range files {
		if action.Invocation.ResolvedFiles != nil && !filepath.IsAbs(file) {
			return false
		}
		target := resolveGrantPath(file, root)
		if !pathgrant.CoversCanonicalTarget(pGrant, target, reqAccess) {
			return false
		}
	}
	return true
}

func resolveGrantPath(path, root string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	if !filepath.IsAbs(path) && !strings.HasPrefix(path, "~/") && path != "~" && root != "" {
		path = strings.TrimRight(root, string(filepath.Separator)) + string(filepath.Separator) + path
	}
	return pathgrant.Canonical(path)
}

func grantedPathGrantCovers(g *RuleApprovalGate, durable []ApprovalGrant, action hitl.ProposedAction) bool {
	if g == nil {
		return false
	}
	targets := g.declaredFileTargets(action)
	if len(targets) == 0 {
		return false
	}
	// Every declared crossing requires coverage.
	for _, target := range targets {
		if !grantedPathCoversTarget(g, durable, action, target) {
			return false
		}
	}
	return true
}

func grantedPathCoversTarget(
	g *RuleApprovalGate, durable []ApprovalGrant, action hitl.ProposedAction, target *gate.FileTarget, rules ...string,
) bool {
	targetPath := pathgrant.Canonical(target.Path)
	if targetPath == "" {
		return false
	}
	reqAccess := pathgrant.AccessRead
	if target.Mode == gate.ModeWrite {
		reqAccess = pathgrant.AccessWrite
	}
	for _, saved := range g.pathGrants(durable, action) {
		grant := *saved.Predicate.Path
		if !grant.Answers(rules) {
			continue
		}
		// Changing a sensitive target requires an exact path grant.
		if (target.Sensitive || target.ProtectedSubject) && grant.Tree {
			if reqAccess == pathgrant.AccessWrite || !g.folderOpens(pathgrant.Canonical(grant.Path), targetPath) {
				continue
			}
		}
		if pathgrant.CoversCanonicalTarget(grant, targetPath, reqAccess) {
			return true
		}
	}
	return false
}

// pathGrants lists the live and the lasting path grants that apply to action.
func (g *RuleApprovalGate) pathGrants(durable []ApprovalGrant, action hitl.ProposedAction) []hitl.ApprovalGrant {
	now := time.Now()
	var paths []hitl.ApprovalGrant
	add := func(grant hitl.ApprovalGrant) {
		p := grant.Predicate.Path
		if p == nil || strings.TrimSpace(p.Path) == "" || grant.ExpiresAt != nil && !grant.ExpiresAt.After(now) || !GrantScopeApplies(grant, action) {
			return
		}
		paths = append(paths, grant)
	}
	if g.grants != nil {
		for _, grant := range g.grants.live(action.Scope.ChatSession()) {
			add(grant)
		}
	}
	for _, grant := range durable {
		add(grant.ToDomain())
	}
	return paths
}

func writeRootGrantCovers(g *RuleApprovalGate, durable []ApprovalGrant, action hitl.ProposedAction) bool {
	rawRoot, _ := action.Invocation.Args["proposed_write_root"].(string)
	root := pathgrant.Canonical(rawRoot)
	if root == "" {
		return false
	}
	tree := confine.ClassifyBlockedWrite(root).Kind == confine.WriteSubjectOrdinary
	now := time.Now()
	matches := func(grant hitl.ApprovalGrant) bool {
		if grant.Predicate.Category != hitl.ApprovalGrantCategoryPath || grant.Predicate.Path == nil || grant.Predicate.Path.Access != pathgrant.AccessWrite {
			return false
		}
		if grant.ExpiresAt != nil && !grant.ExpiresAt.After(now) {
			return false
		}
		if !GrantScopeApplies(grant, action) {
			return false
		}
		p := *grant.Predicate.Path
		if !tree {
			if p.Tree {
				return false
			}
			return pathgrant.CoversCanonicalTarget(p, root, pathgrant.AccessWrite)
		}
		return pathgrant.CoversCanonicalTarget(p, root, pathgrant.AccessWrite)
	}
	if g != nil && g.grants != nil {
		for _, grant := range g.grants.live(action.Scope.ChatSession()) {
			if matches(grant) {
				return true
			}
		}
	}
	for _, grant := range durable {
		if matches(grant.ToDomain()) {
			return true
		}
	}
	return false
}

func hostResourceGrantCovers(g *RuleApprovalGate, durable []ApprovalGrant, action hitl.ProposedAction) bool {
	if len(action.Resources.HostResources) == 0 {
		return false
	}
	covered := map[string]struct{}{}
	if g != nil && g.grants != nil {
		for _, grant := range g.grants.live(action.Scope.ChatSession()) {
			if hostResourceGrantApplies(grant, action) {
				addHostResourcePattern(covered, grant.Predicate.Pattern)
			}
		}
	}
	for _, grant := range durable {
		if hostResourceGrantApplies(grant.ToDomain(), action) {
			addHostResourcePattern(covered, grant.Pattern)
		}
	}
	for _, id := range action.Resources.HostResources {
		if _, ok := covered[strings.TrimSpace(id)]; !ok {
			return false
		}
	}
	return true
}

func hostResourceGrantApplies(grant hitl.ApprovalGrant, action hitl.ProposedAction) bool {
	if grant.Predicate.Category != hitl.ApprovalGrantCategoryHostResource {
		return false
	}
	if grant.ExpiresAt != nil && !grant.ExpiresAt.After(time.Now()) {
		return false
	}
	return GrantScopeApplies(grant, action)
}

// GrantScopeApplies is the device / project / chat binding shared by typed overlays.
func GrantScopeApplies(grant hitl.ApprovalGrant, action hitl.ProposedAction) bool {
	if grant.Scope == hitl.ApprovalGrantScopeChat {
		return strings.TrimSpace(grant.ChatSessionID) == strings.TrimSpace(action.Scope.ChatSession()) &&
			strings.TrimSpace(grant.ProjectID) == strings.TrimSpace(action.Scope.ProjectID)
	}
	return grant.AppliesInProject(action.Scope.ProjectID)
}

func addHostResourcePattern(covered map[string]struct{}, pattern string) {
	for _, id := range strings.Split(pattern, ",") {
		id = strings.TrimSpace(id)
		if id != "" {
			covered[id] = struct{}{}
		}
	}
}

func copySecretGrant(grant hitl.ApprovalGrant) hitl.ApprovalGrant {
	grant.ElevatedEffects = append(grant.ElevatedEffects[:0:0], grant.ElevatedEffects...)
	grant.SecretFingerprints = append([]string(nil), grant.SecretFingerprints...)
	grant.SecretNames = append([]string(nil), grant.SecretNames...)
	grant.SecretRecipients = append([]secretmatch.Recipient(nil), grant.SecretRecipients...)
	grant.Predicate.Path = clonePathPredicate(grant.Predicate.Path)
	grant.Predicate.LocalPort = grant.Predicate.LocalPort.Clone()
	grant.Predicate.Socket = grant.Predicate.Socket.Clone()
	grant.Predicate.DirectIP = grant.Predicate.DirectIP.Clone()
	grant.Predicate.ControlPlane = grant.Predicate.ControlPlane.Clone()
	grant.Predicate.Host = grant.Predicate.Host.Clone()
	grant.Permit = grant.Permit.Clone()
	if grant.ExpiresAt != nil {
		cp := *grant.ExpiresAt
		grant.ExpiresAt = &cp
	}
	return grant
}
