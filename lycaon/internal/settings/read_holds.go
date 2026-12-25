package settings

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/sensitivepath"
)

// ReadHolds judges the files a call finds. One that a location says something
// about is judged as if the call had named it, so the answer to this call's
// card and saved approvals count for found files as they do for named ones.
func (g *RuleApprovalGate) ReadHolds(ctx context.Context, action hitl.ProposedAction) *hitl.ReadHolds {
	if g == nil || g.store == nil {
		return nil
	}
	policy := g.policyFor(ctx, action)
	action.Invocation.ApprovedFileAccess = append(shownReads(action), action.Invocation.ApprovedFileAccess...)
	opened := g.openedReads(policy, action)
	key := g.readHoldsKey(policy, opened)
	found := &foundFiles{g: g, action: action, opened: opened, places: map[string]entriesOfPlace{}}
	return &hitl.ReadHolds{
		Key: key,
		Of: func(path, named string) (hitl.HeldRead, bool) {
			if !found.special(path, named) {
				return hitl.HeldRead{}, false
			}
			match, _ := g.sources.Locations.Match(path, sensitivepath.ModeRead)
			held := hitl.HeldRead{Location: match.Title}
			if held.Location == "" && protectedpath.IsPublicKeyFile(path) {
				held.Location = "A private key or certificate file"
			}
			// A list kept past the call must not follow approvals its key does not name.
			if g.readHoldsKey(policy, g.openedReads(policy, action)) != key {
				return held, true
			}
			read := action
			read.Invocation.Files, read.Invocation.ResolvedFiles = []string{named}, []string{path}
			read.Invocation.NativePathTargets = []hitl.NativePathTarget{{Path: named}}
			if result := g.evaluate(ctx, read, policy); result.Denied || result.Required() {
				return held, true
			}
			return held, g.unopenedKey(policy, read, path)
		},
	}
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
		grant.Path = pathgrant.Canonical(grant.Path)
		opened = append(opened, grant)
	}
	return opened
}

// readHoldsKey names only the approvals that can open a held file, so a stored
// listing survives every other answer.
func (g *RuleApprovalGate) readHoldsKey(policy actionPolicy, opened []pathgrant.Path) string {
	var special []pathgrant.Path
	for _, place := range opened {
		if _, ok := g.sources.Locations.Match(place.Path, sensitivepath.ModeRead); ok || protectedpath.IsPublicKeyFile(place.Path) {
			special = append(special, place)
		}
	}
	// Plain facts always encode.
	raw, _ := json.Marshal([]any{policy.config.Posture, policy.promptsDisabled, special})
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
	if place.refused || place.locations.Match(path) || protectedpath.IsPublicKeyFile(path) {
		return true
	}
	for _, root := range place.below {
		if confine.PathAtOrUnder(path, root) {
			return true
		}
	}
	return false
}

func (f *foundFiles) place(dir string, inside bool) entriesOfPlace {
	inside = inside || rootsContain(workspaceRoots(f.action), dir)
	opened := f.g.openedFolder(f.opened, dir)
	out := entriesOfPlace{locations: f.g.sources.Locations.EntriesOf(dir, opened, inside)}
	out.refused = confine.ControlPlanePathDenied(dir, false, f.action.Scope.SessionScratchRoot, f.action.Scope.SessionOutputRoot)
	roots := confine.SecretReadDenyRoots()
	for _, root := range confine.KeyMaterialReadDenyPaths() {
		if opened == "" || !confine.PathAtOrUnder(opened, root) {
			out.refused = out.refused || confine.PathAtOrUnder(dir, root)
			roots = append(roots, root)
		}
	}
	for _, root := range roots {
		if confine.PathAtOrUnder(root, dir) {
			out.below = append(out.below, root)
		}
	}
	return out
}

// openedFolder is the closest folder over dir that an answer opened for reading.
func (g *RuleApprovalGate) openedFolder(opened []pathgrant.Path, dir string) string {
	closest := ""
	for _, place := range opened {
		if place.Tree && place.Access.Permits(pathgrant.AccessRead) && len(place.Path) > len(closest) && confine.PathAtOrUnder(dir, place.Path) {
			closest = place.Path
		}
	}
	return closest
}

// folderOpens reports whether a folder opened for reading also opens path in
// it. It never decides for a file about which a location says something that
// the folder's own card did not.
func (g *RuleApprovalGate) folderOpens(folder, path string) bool {
	if confine.PathEqual(folder, path) {
		return true
	}
	if confine.ClassifyBlockedWrite(path).Kind == confine.WriteSubjectKeyMaterial &&
		confine.ClassifyBlockedWrite(folder).Kind != confine.WriteSubjectKeyMaterial {
		return false
	}
	return !g.sources.Locations.EntriesOf(filepath.Dir(path), folder, false).Match(path)
}
