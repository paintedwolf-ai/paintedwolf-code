package projectpaths

import (
	"errors"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/tools"
)

// PythonMountKind classifies an entry in a Python invocation layout.
type PythonMountKind string

const (
	PythonMountProject PythonMountKind = "project"
	PythonMountScratch PythonMountKind = "scratch"
	PythonMountOutput  PythonMountKind = "output"
)

// PythonMountBlockReason explains why an attachment cannot be represented at
// its host path inside the Python guest view.
type PythonMountBlockReason string

const (
	PythonMountBlockedNone      PythonMountBlockReason = ""
	PythonMountBlockedReserved  PythonMountBlockReason = "reserved"
	PythonMountBlockedAmbiguous PythonMountBlockReason = "ambiguous"
)

// PythonMountEntry describes one admitted folder in the caller's Python view.
type PythonMountEntry struct {
	Kind          PythonMountKind
	RootID        string
	Label         string
	Variable      string
	Branch        string
	LogicalDir    string
	PhysicalDir   string
	ReadOnly      bool
	Active        bool
	Usable        bool
	BlockedReason PythonMountBlockReason
}

// PythonLayout is the single immutable per-invocation path table shared by
// approval construction and Python execution.
type PythonLayout struct {
	Entries              []PythonMountEntry
	Usable               []PythonMountEntry
	BlockedPaths         []string
	HasSlashMount        bool
	DefaultEntry         *PythonMountEntry
	DefaultBlockedReason PythonMountBlockReason
	SessionScratchDir    string
	SessionOutputDir     string
	SharedTempDir        string
	UnavailableRoots     map[string]error
}

// BuildPythonLayout constructs the caller's immutable Python invocation layout
// from attached/draft roots and session scratch/output areas.
func BuildPythonLayout(tc tools.ToolContext, readOnly bool) PythonLayout {
	active, _ := projectroot.ActiveRoot(tc.Source.Roots, tc.Source.ActiveRootID)
	raw := make([]PythonMountEntry, 0, len(tc.Source.Roots)+2)
	var unavailable map[string]error
	recordUnavailable := func(rootID string, err error) {
		if unavailable == nil {
			unavailable = make(map[string]error)
		}
		if err == nil {
			err = errors.New("root directory unavailable")
		}
		unavailable[rootID] = err
	}

	for _, root := range tc.Source.Roots {
		if root.Outside || root.Path == "" || root.ID == "" {
			continue
		}
		dir, err := tools.CallerRootDir(tc, root)
		if err != nil || strings.TrimSpace(dir) == "" {
			recordUnavailable(root.ID, err)
			continue
		}
		branch, err := tc.SourceBranch(root.ID)
		if err != nil {
			recordUnavailable(root.ID, err)
			continue
		}
		label := root.Label
		if label == "" {
			label = root.ID
		}
		logical := normalizeGuestPosix(filepath.ToSlash(filepath.Clean(dir)))
		physical := canonicalMountDir(dir)
		entry := PythonMountEntry{
			Kind:        PythonMountProject,
			RootID:      root.ID,
			Label:       label,
			Variable:    root.Variable,
			Branch:      branch.String(),
			LogicalDir:  logical,
			PhysicalDir: physical,
			ReadOnly:    readOnly,
			Active:      root.ID == active.ID,
			Usable:      true,
		}
		if pythonruntime.IsReservedGuestPath(logical) {
			entry.Usable = false
			entry.BlockedReason = PythonMountBlockedReserved
		}
		raw = append(raw, entry)
	}

	var scratchDir, outputDir, sharedTempDir string
	if s := strings.TrimSpace(tc.Host.SessionScratchDir); s != "" {
		clean := filepath.Clean(s)
		scratchDir = normalizeGuestPosix(filepath.ToSlash(clean))
		sharedTempDir = normalizeGuestPosix(filepath.ToSlash(enginepaths.ProgramTempUnder(clean)))
		entry := PythonMountEntry{
			Kind:        PythonMountScratch,
			RootID:      projectroot.VirtualScratchLabel,
			Label:       projectroot.VirtualScratchLabel,
			Variable:    projectroot.VirtualScratchLabel,
			LogicalDir:  scratchDir,
			PhysicalDir: canonicalMountDir(clean),
			ReadOnly:    readOnly,
			Usable:      true,
		}
		if pythonruntime.IsReservedGuestPath(scratchDir) {
			entry.Usable = false
			entry.BlockedReason = PythonMountBlockedReserved
		}
		raw = append(raw, entry)
	}
	if o := strings.TrimSpace(tc.Host.SessionOutputDir); o != "" {
		clean := filepath.Clean(o)
		outputDir = normalizeGuestPosix(filepath.ToSlash(clean))
		entry := PythonMountEntry{
			Kind:        PythonMountOutput,
			RootID:      projectroot.VirtualOutputLabel,
			Label:       projectroot.VirtualOutputLabel,
			Variable:    projectroot.VirtualOutputLabel,
			LogicalDir:  outputDir,
			PhysicalDir: canonicalMountDir(clean),
			ReadOnly:    true,
			Usable:      true,
		}
		if pythonruntime.IsReservedGuestPath(outputDir) {
			entry.Usable = false
			entry.BlockedReason = PythonMountBlockedReserved
		}
		raw = append(raw, entry)
	}

	// Detect same-path collisions: coalesce only when root, branch, backing
	// identity, and authority agree; otherwise mark all conflicting entries
	// ambiguous and block that guest spelling.
	byPath := make(map[string][]int, len(raw))
	for i, e := range raw {
		if e.LogicalDir == "" {
			continue
		}
		byPath[e.LogicalDir] = append(byPath[e.LogicalDir], i)
	}
	blockedSet := make(map[string]struct{})
	coalesced := make(map[int]bool)
	for guestPath, idxs := range byPath {
		if len(idxs) <= 1 {
			continue
		}
		first := raw[idxs[0]]
		conflict := false
		for _, idx := range idxs[1:] {
			other := raw[idx]
			if !sameMountIdentity(first, other) {
				conflict = true
				break
			}
		}
		if conflict {
			blockedSet[guestPath] = struct{}{}
			for _, idx := range idxs {
				raw[idx].Usable = false
				if raw[idx].BlockedReason == PythonMountBlockedNone {
					raw[idx].BlockedReason = PythonMountBlockedAmbiguous
				}
			}
		} else {
			for _, idx := range idxs[1:] {
				if raw[idx].Active {
					raw[idxs[0]].Active = true
				}
				coalesced[idx] = true
			}
		}
	}

	layout := PythonLayout{
		Entries:           raw,
		SessionScratchDir: scratchDir,
		SessionOutputDir:  outputDir,
		SharedTempDir:     sharedTempDir,
		UnavailableRoots:  unavailable,
	}
	for p := range blockedSet {
		layout.BlockedPaths = append(layout.BlockedPaths, p)
	}
	sort.Strings(layout.BlockedPaths)

	for i := range raw {
		e := raw[i]
		if e.Active && !e.Usable {
			layout.DefaultBlockedReason = e.BlockedReason
		}
		if !e.Usable || coalesced[i] {
			continue
		}
		layout.Usable = append(layout.Usable, e)
		if e.LogicalDir == "/" {
			layout.HasSlashMount = true
		}
	}
	for i := range layout.Usable {
		if layout.Usable[i].Active {
			layout.DefaultEntry = &layout.Usable[i]
			break
		}
	}
	if layout.DefaultEntry == nil && layout.DefaultBlockedReason == PythonMountBlockedNone {
		for i := range layout.Usable {
			if layout.Usable[i].Kind == PythonMountProject {
				layout.DefaultEntry = &layout.Usable[i]
				break
			}
		}
	}
	if !hasProjectFolder(tc) {
		for i := range layout.Usable {
			if layout.Usable[i].Kind == PythonMountScratch {
				layout.DefaultEntry = &layout.Usable[i]
				break
			}
		}
	}
	return layout
}

// hasProjectFolder reports whether the session has a project folder. Without
// one, Python starts in the session scratch folder. A project folder that
// cannot be used is never replaced by it.
func hasProjectFolder(tc tools.ToolContext) bool {
	return slices.ContainsFunc(tc.Source.Roots, func(root projectroot.RootRef) bool { return !root.Outside })
}

// FolderEnv returns the direct Python folder environment bindings: every usable
// entry's Variable mapped to its host-spelled LogicalDir.
func (l PythonLayout) FolderEnv() map[string]string {
	env := make(map[string]string, len(l.Usable))
	for _, e := range l.Usable {
		if e.Variable == "" || e.LogicalDir == "" {
			continue
		}
		env[e.Variable] = e.LogicalDir
	}
	if len(env) == 0 {
		return nil
	}
	return env
}

// IsBlockedPath reports whether guestPath equals or lies beneath a blocked
// ambiguous mount spelling.
func (l PythonLayout) IsBlockedPath(guestPath string) bool {
	cleaned := normalizeGuestPosix(guestPath)
	for _, blocked := range l.BlockedPaths {
		if pathAtOrUnderPosix(cleaned, blocked) {
			return true
		}
	}
	return false
}

// MatchAbsolute selects the most specific usable mount entry whose LogicalDir
// (or PhysicalDir) encloses guestPath on a component boundary. Returns false
// if guestPath falls in a reserved subtree, a blocked ambiguous spelling, or
// outside every usable mount.
func (l PythonLayout) MatchAbsolute(guestPath string) (PythonMountEntry, string, bool) {
	cleaned := normalizeGuestPosix(guestPath)
	if cleaned == "" || pythonruntime.IsReservedGuestPath(cleaned) || l.IsBlockedPath(cleaned) {
		return PythonMountEntry{}, "", false
	}
	var (
		best    PythonMountEntry
		bestRel string
		bestLen = -1
		found   bool
	)
	for _, e := range l.Usable {
		if rel, ok := relUnderPosix(e.LogicalDir, cleaned); ok {
			if len(e.LogicalDir) > bestLen {
				best = e
				bestRel = rel
				bestLen = len(e.LogicalDir)
				found = true
			}
		}
	}
	if found {
		return best, bestRel, true
	}
	// Fallback to canonical physical comparison (e.g. macOS /var -> /private/var).
	canonCand := canonicalMountDir(filepath.FromSlash(cleaned))
	if canonCand == "" {
		return PythonMountEntry{}, "", false
	}
	for _, e := range l.Usable {
		if e.PhysicalDir == "" {
			continue
		}
		if rel, ok := relUnderPosix(e.PhysicalDir, canonCand); ok {
			if len(e.PhysicalDir) > bestLen {
				best = e
				bestRel = rel
				bestLen = len(e.PhysicalDir)
				found = true
			}
		}
	}
	return best, bestRel, found
}

func sameMountIdentity(a, b PythonMountEntry) bool {
	return a.Kind == b.Kind &&
		a.RootID == b.RootID &&
		a.Branch == b.Branch &&
		a.PhysicalDir == b.PhysicalDir &&
		a.ReadOnly == b.ReadOnly
}

func canonicalMountDir(dir string) string {
	clean := filepath.Clean(dir)
	canon := fspath.CanonicalPath(clean)
	if canon == "" {
		return normalizeGuestPosix(filepath.ToSlash(clean))
	}
	return normalizeGuestPosix(filepath.ToSlash(canon))
}

func normalizeGuestPosix(p string) string {
	if p == "" {
		return ""
	}
	cleaned := path.Clean(p)
	if !strings.HasPrefix(cleaned, "/") {
		return ""
	}
	return cleaned
}

func joinGuestPosix(base, rel string) string {
	base = normalizeGuestPosix(base)
	if rel == "" || rel == "." {
		return base
	}
	if base == "/" {
		return "/" + strings.TrimPrefix(rel, "/")
	}
	return base + "/" + strings.TrimPrefix(rel, "/")
}

func pathAtOrUnderPosix(candidate, prefix string) bool {
	if candidate == prefix {
		return true
	}
	if prefix == "/" {
		return strings.HasPrefix(candidate, "/")
	}
	return strings.HasPrefix(candidate, prefix+"/")
}

func relUnderPosix(base, candidate string) (string, bool) {
	if !pathAtOrUnderPosix(candidate, base) {
		return "", false
	}
	if candidate == base {
		return "", true
	}
	if base == "/" {
		return strings.TrimPrefix(candidate, "/"), true
	}
	return strings.TrimPrefix(candidate, base+"/"), true
}
