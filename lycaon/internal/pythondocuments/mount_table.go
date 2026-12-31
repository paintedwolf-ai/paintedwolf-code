package pythondocuments

import (
	"path"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// mountTable knows where the program's roots are mounted: which root and file a
// guest path names, which paths are refused, and how a root spells its names. It
// never changes after construction, so reading it needs no lock.
type mountTable struct {
	defaultRoot    RootSpec
	rootsByID      map[string]RootSpec
	mountList      []RootSpec
	blockedPaths   []string
	sharedTempPath string
}

func newMountTable(cfg OverlayConfig) *mountTable {
	rootsByID := make(map[string]RootSpec, len(cfg.Roots))
	var defaultRoot RootSpec
	hasDefault := false
	for _, r := range cfg.Roots {
		if r.ID == "" {
			r.ID = "default"
		}
		if r.Label == "" {
			r.Label = r.ID
		}
		rootsByID[r.ID] = r
		if r.Default || !hasDefault {
			defaultRoot = r
			hasDefault = true
		}
	}
	if !hasDefault {
		defaultRoot = RootSpec{ID: "default", Label: "workspace", Default: true}
		rootsByID[defaultRoot.ID] = defaultRoot
	}
	return &mountTable{
		defaultRoot:    defaultRoot,
		rootsByID:      rootsByID,
		mountList:      append([]RootSpec(nil), cfg.Roots...),
		blockedPaths:   append([]string(nil), cfg.BlockedPaths...),
		sharedTempPath: cfg.SharedTempPath,
	}
}

// root returns the root mounted with this branch, else the root of this ID,
// else the default root.
func (m *mountTable) root(rootID, branch string) RootSpec {
	for _, r := range m.mountList {
		if r.ID == rootID && r.Branch == branch {
			return r
		}
	}
	if r, ok := m.rootsByID[rootID]; ok {
		return r
	}
	return m.defaultRoot
}

func (m *mountTable) canonicalKey(target pythonruntime.CanonicalTarget) CanonicalKey {
	k := CanonicalKeyOf(target)
	if k.Namespace == pythonruntime.NamespaceWorkspace && k.RelPath != "" {
		if r, ok := m.rootsByID[k.RootID]; ok && r.Folding.Folds() {
			k.RelPath = r.Folding.RelKey(k.RelPath)
		}
	}
	return k
}

func (m *mountTable) resolvePath(raw string) (pythonruntime.CanonicalTarget, RootSpec, pythonruntime.Errno) {
	// Preserve exact filename bytes (including leading/trailing whitespace and
	// literal "@" names).
	if raw == "" {
		return pythonruntime.CanonicalTarget{}, RootSpec{}, pythonruntime.ErrnoENOENT
	}
	if raw == "/dev/null" {
		return pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceNullDevice}, RootSpec{}, pythonruntime.ErrnoSuccess
	}

	// Host-spelled absolute paths match the most specific mounted RootSpec
	// (rejecting reserved subtrees, blocked collisions, and shared temp).
	if strings.HasPrefix(raw, "/") {
		if target, root, matched, errno := m.matchAbsoluteGuestPath(raw); matched {
			return target, root, errno
		}
		return pythonruntime.CanonicalTarget{}, RootSpec{}, pythonruntime.ErrnoEACCES
	}

	// Relative path against the default root (used by direct OverlayAdapter
	// callers without a RootAdapter wrapper).
	cleaned, ok := cleanConfinedRel(raw)
	if !ok {
		return pythonruntime.CanonicalTarget{}, RootSpec{}, pythonruntime.ErrnoEACCES
	}
	if m.defaultRoot.GuestPath != "" {
		joined := m.defaultRoot.GuestPath
		if cleaned != "" {
			if joined == "/" {
				joined = "/" + cleaned
			} else {
				joined = joined + "/" + cleaned
			}
		}
		if target, root, matched, errno := m.matchAbsoluteGuestPath(joined); matched {
			return target, root, errno
		}
	}
	return pythonruntime.CanonicalTarget{
		Namespace: pythonruntime.NamespaceWorkspace,
		RootID:    m.defaultRoot.ID,
		Branch:    m.defaultRoot.Branch,
		RelPath:   cleaned,
	}, m.defaultRoot, pythonruntime.ErrnoSuccess
}

func cleanConfinedRel(rel string) (string, bool) {
	if rel == "" || rel == "." {
		return "", true
	}
	cleaned := path.Clean(rel)
	if cleaned == "." {
		return "", true
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", false
	}
	return strings.TrimPrefix(cleaned, "/"), true
}

func (m *mountTable) rootForTarget(target pythonruntime.CanonicalTarget) (RootSpec, bool) {
	for _, r := range m.mountList {
		if r.ID == target.RootID && r.Branch == target.Branch {
			return r, true
		}
	}
	if r, ok := m.rootsByID[target.RootID]; ok {
		return r, true
	}
	return RootSpec{}, false
}

func (m *mountTable) isTargetReadOnly(target pythonruntime.CanonicalTarget) bool {
	if target.Namespace == pythonruntime.NamespaceRuntime || target.Namespace == pythonruntime.NamespacePackages {
		return true
	}
	if r, ok := m.rootForTarget(target); ok {
		return r.ReadOnly
	}
	return false
}

func (m *mountTable) guestPathForTarget(target pythonruntime.CanonicalTarget) (string, bool) {
	r, ok := m.rootForTarget(target)
	if !ok || !strings.HasPrefix(r.GuestPath, "/") {
		return "", false
	}
	base := path.Clean(r.GuestPath)
	rel := cleanRelPath(target.RelPath)
	if rel == "" {
		return base, true
	}
	if base == "/" {
		return "/" + rel, true
	}
	return base + "/" + rel, true
}

func matchAbsPrefixWithFolding(candidate, base string, folding layeredfs.NameFolding) (string, bool) {
	cleanBase := path.Clean(base)
	if cleanBase == "" || !strings.HasPrefix(cleanBase, "/") {
		return "", false
	}
	if candidate == cleanBase {
		return "", true
	}
	if cleanBase == "/" {
		return strings.TrimPrefix(candidate, "/"), true
	}
	if strings.HasPrefix(candidate, cleanBase+"/") {
		return strings.TrimPrefix(candidate, cleanBase+"/"), true
	}
	if !folding.Folds() {
		return "", false
	}
	candParts := strings.Split(strings.TrimPrefix(candidate, "/"), "/")
	baseParts := strings.Split(strings.TrimPrefix(cleanBase, "/"), "/")
	if len(candParts) < len(baseParts) {
		return "", false
	}
	for i, bp := range baseParts {
		if folding.RelKey(candParts[i]) != folding.RelKey(bp) {
			return "", false
		}
	}
	if len(candParts) == len(baseParts) {
		return "", true
	}
	return strings.Join(candParts[len(baseParts):], "/"), true
}

func joinAbsPosix(base, rel string) string {
	cleanBase := path.Clean(base)
	if !strings.HasPrefix(cleanBase, "/") {
		return ""
	}
	cleanRel := cleanRelPath(rel)
	if cleanRel == "" {
		return cleanBase
	}
	if cleanBase == "/" {
		return "/" + cleanRel
	}
	return cleanBase + "/" + cleanRel
}

func checkDeniedAbsPath(blockedPaths []string, sharedTempPath, cleaned string, folding layeredfs.NameFolding) bool {
	if cleaned == "" {
		return false
	}
	if pythonruntime.IsReservedGuestPath(cleaned) {
		return true
	}
	for _, blocked := range blockedPaths {
		if _, ok := matchAbsPrefixWithFolding(cleaned, blocked, folding); ok {
			return true
		}
	}
	if sharedTempPath != "" {
		if _, ok := matchAbsPrefixWithFolding(cleaned, sharedTempPath, folding); ok {
			return true
		}
	}
	return false
}

func absPathDepth(cleaned string) int {
	trimmed := strings.TrimPrefix(path.Clean(cleaned), "/")
	if trimmed == "" {
		return 0
	}
	return strings.Count(trimmed, "/") + 1
}

func relPathDepth(rel string) int {
	c := cleanRelPath(rel)
	if c == "" {
		return 0
	}
	return strings.Count(c, "/") + 1
}

func bestMountForSpelling(mountList []RootSpec, cleaned string) (best RootSpec, bestRel string, found bool, conflict bool) {
	bestDepth := -1
	for _, r := range mountList {
		for _, base := range []string{r.GuestPath, r.PhysicalDir} {
			bp := path.Clean(base)
			if bp == "" || !strings.HasPrefix(bp, "/") {
				continue
			}
			rel, ok := matchAbsPrefixWithFolding(cleaned, bp, r.Folding)
			if !ok {
				continue
			}
			depth := absPathDepth(bp)
			if depth > bestDepth {
				best = r
				bestRel = rel
				bestDepth = depth
				found = true
				conflict = false
			} else if depth == bestDepth && found && (r.ID != best.ID || r.Branch != best.Branch || r.ReadOnly != best.ReadOnly) {
				conflict = true
			}
		}
	}
	return best, bestRel, found, conflict
}

// matchAbsoluteGuestPath resolves an absolute host-spelled guest path against
// the mounted RootSpecs, resolving both equivalent logical and physical
// spellings for deny-list, shared-temp, and nested-mount authority checks.
func (m *mountTable) matchAbsoluteGuestPath(absPath string) (pythonruntime.CanonicalTarget, RootSpec, bool, pythonruntime.Errno) {
	cleaned := path.Clean(absPath)
	if !strings.HasPrefix(cleaned, "/") {
		return pythonruntime.CanonicalTarget{}, RootSpec{}, false, pythonruntime.ErrnoSuccess
	}
	if checkDeniedAbsPath(m.blockedPaths, m.sharedTempPath, cleaned, layeredfs.NameFolding{}) {
		return pythonruntime.CanonicalTarget{}, RootSpec{}, true, pythonruntime.ErrnoEACCES
	}

	best, bestRel, found, conflict := bestMountForSpelling(m.mountList, cleaned)
	if conflict {
		return pythonruntime.CanonicalTarget{}, RootSpec{}, true, pythonruntime.ErrnoEACCES
	}
	if !found {
		return pythonruntime.CanonicalTarget{}, RootSpec{}, false, pythonruntime.ErrnoSuccess
	}

	seen := make(map[string]struct{}, 4)
	for {
		equiv := []string{cleaned}
		if lp := joinAbsPosix(best.GuestPath, bestRel); lp != "" {
			equiv = append(equiv, lp)
		}
		if pp := joinAbsPosix(best.PhysicalDir, bestRel); pp != "" {
			equiv = append(equiv, pp)
		}
		reselected := false
		bestRelDepth := relPathDepth(bestRel)
		for _, cand := range equiv {
			if checkDeniedAbsPath(m.blockedPaths, m.sharedTempPath, cand, best.Folding) {
				return pythonruntime.CanonicalTarget{}, RootSpec{}, true, pythonruntime.ErrnoEACCES
			}
			if _, ok := seen[cand]; ok {
				continue
			}
			seen[cand] = struct{}{}
			m2, rel2, found2, conflict2 := bestMountForSpelling(m.mountList, cand)
			if conflict2 {
				return pythonruntime.CanonicalTarget{}, RootSpec{}, true, pythonruntime.ErrnoEACCES
			}
			if found2 && (m2.ID != best.ID || m2.Branch != best.Branch) {
				d2 := relPathDepth(rel2)
				if d2 < bestRelDepth {
					best = m2
					bestRel = rel2
					reselected = true
					break
				}
				if d2 == bestRelDepth {
					return pythonruntime.CanonicalTarget{}, RootSpec{}, true, pythonruntime.ErrnoEACCES
				}
			}
		}
		if !reselected {
			break
		}
	}

	return pythonruntime.CanonicalTarget{
		Namespace: pythonruntime.NamespaceWorkspace,
		RootID:    best.ID,
		Branch:    best.Branch,
		RelPath:   bestRel,
	}, best, true, pythonruntime.ErrnoSuccess
}

func (m *mountTable) splitTarget(target pythonruntime.CanonicalTarget) (dir CanonicalKey, name string) {
	key := m.canonicalKey(target)
	dir = m.canonicalKey(parentTarget(target))
	return dir, path.Base(key.RelPath)
}
