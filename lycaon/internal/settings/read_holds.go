package settings

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/pkg/api"
)

// ReadHolds judges the files a call finds. One that a location or a path rule
// says something about is judged as if the call had named it, so the answer to
// this call's card and saved approvals count for found files as they do for
// named ones.
func (g *RuleApprovalGate) ReadHolds(ctx context.Context, action hitl.ProposedAction) *hitl.ReadHolds {
	if g == nil || g.store == nil {
		return nil
	}
	policy := g.policyFor(ctx, action)
	action.Invocation.ApprovedFileAccess = append(shownReads(action), action.Invocation.ApprovedFileAccess...)
	action = withRuledFiles(policy.layers, action)
	rules := policy.readRules(ruleFolders(action.Scope))
	opened := g.openedReads(policy, action)
	key := g.readHoldsKey(policy, rules, opened, action)
	found := &foundFiles{g: g, action: action, opened: opened, places: map[string]entriesOfPlace{}}
	return &hitl.ReadHolds{
		Key:   key,
		Ruled: len(rules) > 0,
		Asks:  func(path string, write bool) bool { return g.asksForFile(policy, action, path, write) },
		Of: func(file hitl.FoundFile) (hitl.HeldRead, bool) {
			special := found.special(file.Path, file.Named)
			covering := slices.IndexFunc(rules, func(rule readRule) bool { return coversFound(rule.bound, file) })
			if !special && covering < 0 {
				return hitl.HeldRead{}, false
			}
			var held hitl.HeldRead
			if special {
				match, _ := g.sources.Locations.ClassifyResolved(file.Path, sensitivepath.ModeRead)
				held.Location = match.Title
			}
			// A list kept past the call must not follow approvals its key does not name.
			if g.readHoldsKey(policy, rules, g.openedReads(policy, action), action) != key {
				if covering >= 0 {
					held.Rule, held.Denies = rules[covering].rule.Pattern, rules[covering].rule.Effect == ApprovalEffectDeny
				}
				return held, true
			}
			read := action
			read.Invocation.Files, read.Invocation.ResolvedFiles = []string{file.Named}, []string{file.Path}
			read.Invocation.NativePathTargets = []hitl.NativePathTarget{{Path: file.Named}}
			read.Invocation.EntryFiles, read.Invocation.Places = []string{foundEntry(file)}, nil
			result := g.evaluate(ctx, read, policy)
			if !result.Denied && !result.Required() {
				held.Closed = special && g.unopenedKey(policy, read, file.Path)
				return held, held.Closed
			}
			if at := slices.IndexFunc(result.MatchedRules, func(rule hitl.ApprovalRuleMatch) bool { return rule.Category == string(ApprovalCategoryPath) }); at >= 0 {
				held.Rule, held.Denies = result.MatchedRules[at].Pattern, result.Denied
			}
			// A rule on the call as a whole was answered before it found a file.
			return held, special || held.Rule != ""
		},
	}
}

// asksForFile reports whether the sensitive location question covers path.
func (g *RuleApprovalGate) asksForFile(policy actionPolicy, action hitl.ProposedAction, path string, write bool) bool {
	if policy.promptsDisabled || !policy.config.Posture.Enables(api.GateSensitiveLocation) {
		return false
	}
	action.Invocation.Files, action.Invocation.ResolvedFiles = []string{path}, []string{pathgrant.Canonical(path)}
	action.Invocation.EntryFiles, action.Invocation.Places = nil, nil
	action.Invocation.NativePathTargets = []hitl.NativePathTarget{{Path: path, Write: write}}
	return slices.ContainsFunc(g.declaredFileTargets(action), func(target *gate.FileTarget) bool {
		return target.ProtectedSubject || target.OutsideRoots && target.Sensitive
	})
}

// readRule is a path rule that can hold a read, bound to the call's folders.
type readRule struct {
	rule  ApprovalRule
	bound pathrule.Bound
}

func (p actionPolicy) readRules(folders []pathrule.Folder) []readRule {
	var held []readRule
	for _, layer := range [][]ApprovalRule{p.layers.Device, p.layers.Project} {
		for _, rule := range layer {
			if rule.Category == ApprovalCategoryPath && (rule.Effect == ApprovalEffectDeny || rule.Effect == ApprovalEffectAsk && !p.promptsDisabled) {
				held = append(held, readRule{rule: rule, bound: pathrule.Bind(rule.pathRules(folders))})
			}
		}
	}
	return held
}

// unopenedKey reports key material outside the project that no grant names. The
// path resolver refuses it also where nothing asks.
func (g *RuleApprovalGate) unopenedKey(policy actionPolicy, read hitl.ProposedAction, path string) bool {
	if confine.ClassifyBlockedWrite(path).Kind != confine.WriteSubjectKeyMaterial || rootsContain(workspaceRoots(read), path) {
		return false
	}
	target := &gate.FileTarget{Path: path, Mode: gate.ModeRead, OutsideRoots: true, ProtectedSubject: true}
	return !g.currentActionCoversTarget(read, target) && !grantedPathCoversTarget(g, policy.config.Grants, read, target)
}

// shownReads are the files and folders this call's answered card named for
// reading, inside the project as well.
func shownReads(action hitl.ProposedAction) []pathgrant.Path {
	review := action.Invocation.CurrentActionReview
	if review == nil {
		return nil
	}
	var reads []pathgrant.Path
	for _, file := range review.Shown.Files {
		if file.Change != hitl.FileRead {
			continue
		}
		info, err := os.Stat(file.Path)
		reads = append(reads, pathgrant.Path{Path: file.Path, Access: pathgrant.AccessRead, Tree: err == nil && info.IsDir()})
	}
	return reads
}

// openedReads lists the places that answers opened to action for reading.
func (g *RuleApprovalGate) openedReads(policy actionPolicy, action hitl.ProposedAction) []pathgrant.Path {
	opened := append([]pathgrant.Path(nil), action.Invocation.ApprovedFileAccess...)
	for _, grant := range g.pathGrants(policy.config.Grants, action) {
		place := *grant.Predicate.Path
		place.Path = pathgrant.Canonical(place.Path)
		opened = append(opened, place)
	}
	return opened
}

// readHoldsKey names only the approvals that can open a held file, so a stored
// listing survives every other answer.
func (g *RuleApprovalGate) readHoldsKey(policy actionPolicy, rules []readRule, opened []pathgrant.Path, action hitl.ProposedAction) string {
	var special []pathgrant.Path
	for _, place := range opened {
		if _, ok := g.sources.Locations.ClassifyResolved(place.Path, sensitivepath.ModeRead); ok {
			special = append(special, place)
		}
	}
	parts := []any{policy.config.Posture, policy.promptsDisabled, special}
	if len(rules) > 0 {
		// Any answer about a rule or one of its files can open a covered file.
		held := make([]ApprovalRule, 0, len(rules))
		folders := make([]string, 0, len(rules))
		for _, rule := range rules {
			held, folders = append(held, rule.rule), append(folders, rule.rule.Source.Folder)
		}
		var reviewed []hitl.ShownFile
		if review := action.Invocation.CurrentActionReview; review != nil {
			reviewed = review.Shown.Files
		}
		if (savedAnswers{g, policy.config, action}).exactApproval() {
			parts = append(parts, action.Invocation.RuledFiles)
		}
		parts = append(parts, approvalRuleMatches(held, ""), folders, action.Scope.Folders, g.ListGrants(action.Scope.ChatSession()), reviewed, opened)
	}
	// Plain facts always encode.
	raw, err := json.Marshal(parts)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// foundFiles passes the ordinary files of a walk without the full judgement.
type foundFiles struct {
	g      *RuleApprovalGate
	action hitl.ProposedAction
	opened []pathgrant.Path

	mu     sync.Mutex
	places map[string]entriesOfPlace
}

// entriesOfPlace judges what is in one directory.
type entriesOfPlace struct {
	locations sensitivepath.Entries
	// refused holds the host's own places and key material: all of the
	// directory, or the roots below it.
	refused bool
	below   []string
}

// Walks finish one directory before they need many others again.
const rememberedPlaces = 1024

func (f *foundFiles) special(path, named string) bool {
	dir := filepath.Dir(path)
	f.mu.Lock()
	place, ok := f.places[dir]
	f.mu.Unlock()
	if !ok {
		place = f.place(dir, !filepath.IsAbs(named))
		f.mu.Lock()
		if len(f.places) >= rememberedPlaces {
			clear(f.places)
		}
		f.places[dir] = place
		f.mu.Unlock()
	}
	if place.refused || place.locations.Match(path) {
		return true
	}
	for _, root := range place.below {
		if fspath.PathAtOrUnder(path, root) {
			return true
		}
	}
	return false
}

func (f *foundFiles) place(dir string, inside bool) entriesOfPlace {
	inside = inside || rootsContain(workspaceRoots(f.action), dir)
	opened := openedFolder(f.opened, dir)
	out := entriesOfPlace{locations: f.g.sources.Locations.EntriesOf(dir, opened, inside)}
	out.refused = confine.ControlPlanePathDenied(dir, false, f.action.Scope.SessionScratchRoot, f.action.Scope.SessionOutputRoot)
	roots := confine.SecretReadDenyRoots()
	for _, root := range confine.KeyMaterialReadDenyPaths() {
		if opened == "" || !fspath.PathAtOrUnder(opened, root) {
			out.refused = out.refused || fspath.PathAtOrUnder(dir, root)
			roots = append(roots, root)
		}
	}
	for _, root := range roots {
		if fspath.PathAtOrUnder(root, dir) {
			out.below = append(out.below, root)
		}
	}
	return out
}

// openedFolder is the closest folder over dir that an answer opened for reading.
func openedFolder(opened []pathgrant.Path, dir string) string {
	closest := ""
	for _, place := range opened {
		if place.Tree && place.Access.Permits(pathgrant.AccessRead) && len(place.Path) > len(closest) && fspath.PathAtOrUnder(dir, place.Path) {
			closest = place.Path
		}
	}
	return closest
}

// folderOpens reports whether a folder opened for reading also opens path in
// it. It never decides for a file about which a location says something that
// the folder's own card did not.
func (g *RuleApprovalGate) folderOpens(folder, path string) bool {
	if fspath.PathEqual(folder, path) {
		return true
	}
	if confine.ClassifyBlockedWrite(path).Kind == confine.WriteSubjectKeyMaterial &&
		confine.ClassifyBlockedWrite(folder).Kind != confine.WriteSubjectKeyMaterial {
		return false
	}
	return !g.sources.Locations.EntriesOf(filepath.Dir(path), folder, false).Match(path)
}
