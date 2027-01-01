package projectpaths

import (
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
}

// BuildPythonLayout constructs the caller's immutable Python invocation layout
// from attached/draft roots and session scratch/output areas.
func BuildPythonLayout(tc tools.ToolContext, readOnly bool) PythonLayout {
	var layout PythonLayout
	entries := projectMounts(tc, readOnly)
	if dir := strings.TrimSpace(tc.Host.SessionScratchDir); dir != "" {
		scratch := sessionMount(PythonMountScratch, projectroot.VirtualScratchLabel, dir, readOnly)
		entries = append(entries, scratch)
		layout.SessionScratchDir = scratch.LogicalDir
		layout.SharedTempDir = normalizeGuestPosix(filepath.ToSlash(enginepaths.ProgramTempUnder(filepath.Clean(dir))))
	}
	if dir := strings.TrimSpace(tc.Host.SessionOutputDir); dir != "" {
		output := sessionMount(PythonMountOutput, projectroot.VirtualOutputLabel, dir, true)
		entries = append(entries, output)
		layout.SessionOutputDir = output.LogicalDir
	}
	for i := range entries {
		if pythonruntime.IsReservedGuestPath(entries[i].LogicalDir) {
			entries[i].Usable, entries[i].BlockedReason = false, PythonMountBlockedReserved
		}
	}
	repeated, blocked := settleSharedPaths(entries)
	layout.Entries, layout.BlockedPaths = entries, blocked

	for i, entry := range entries {
		if entry.Active && !entry.Usable {
			layout.DefaultBlockedReason = entry.BlockedReason
		}
		if !entry.Usable || repeated[i] {
			continue
		}
		layout.Usable = append(layout.Usable, entry)
		if entry.LogicalDir == "/" {
			layout.HasSlashMount = true
		}
	}
	layout.DefaultEntry = layout.startFolder(hasProjectFolder(tc))
	return layout
}

// projectMounts are the caller's own folders of the attached and draft roots.
func projectMounts(tc tools.ToolContext, readOnly bool) []PythonMountEntry {
	active, _ := projectroot.ActiveRoot(tc.Source.Roots, tc.Source.ActiveRootID)
	entries := make([]PythonMountEntry, 0, len(tc.Source.Roots)+2)
	for _, root := range tc.Source.Roots {
		if root.Outside || root.Path == "" || root.ID == "" {
			continue
		}
		dir, err := tools.CallerRootDir(tc, root)
		if err != nil || strings.TrimSpace(dir) == "" {
			continue
		}
		branch, err := tc.SourceBranch(root.ID)
		if err != nil {
			continue
		}
		label := root.Label
		if label == "" {
			label = root.ID
		}
		entries = append(entries, PythonMountEntry{
			Kind:        PythonMountProject,
			RootID:      root.ID,
			Label:       label,
			Variable:    root.Variable,
			Branch:      branch.String(),
			LogicalDir:  normalizeGuestPosix(filepath.ToSlash(filepath.Clean(dir))),
			PhysicalDir: canonicalMountDir(dir),
			ReadOnly:    readOnly,
			Active:      root.ID == active.ID,
			Usable:      true,
		})
	}
	return entries
}

// sessionMount is a folder of the session itself, which one name identifies.
func sessionMount(kind PythonMountKind, name, dir string, readOnly bool) PythonMountEntry {
	return PythonMountEntry{
		Kind:        kind,
		RootID:      name,
		Label:       name,
		Variable:    name,
		LogicalDir:  normalizeGuestPosix(filepath.ToSlash(filepath.Clean(dir))),
		PhysicalDir: canonicalMountDir(dir),
		ReadOnly:    readOnly,
		Usable:      true,
	}
}

// settleSharedPaths settles the entries that have the same guest path. Entries
// that agree in root, branch, backing folder and authority are one mount: the
// first stands for it, and the others are repeated. Otherwise none of them is
// usable and the path is blocked.
func settleSharedPaths(entries []PythonMountEntry) (repeated map[int]bool, blocked []string) {
	byPath := make(map[string][]int, len(entries))
	for i, entry := range entries {
		if entry.LogicalDir != "" {
			byPath[entry.LogicalDir] = append(byPath[entry.LogicalDir], i)
		}
	}
	repeated = make(map[int]bool)
	for guestPath, sharing := range byPath {
		first, others := &entries[sharing[0]], sharing[1:]
		if slices.ContainsFunc(others, func(i int) bool { return !sameMountIdentity(*first, entries[i]) }) {
			blocked = append(blocked, guestPath)
			for _, i := range sharing {
				entries[i].Usable = false
				if entries[i].BlockedReason == PythonMountBlockedNone {
					entries[i].BlockedReason = PythonMountBlockedAmbiguous
				}
			}
			continue
		}
		for _, i := range others {
			first.Active = first.Active || entries[i].Active
			repeated[i] = true
		}
	}
	sort.Strings(blocked)
	return repeated, blocked
}

// startFolder is the usable folder in which Python starts: the active one, or
// the first project folder when none is active. An active folder that is
// blocked has no replacement. Without a project folder it is session scratch.
func (l PythonLayout) startFolder(hasProject bool) *PythonMountEntry {
	if i := slices.IndexFunc(l.Usable, func(e PythonMountEntry) bool { return e.Active }); i >= 0 {
		return &l.Usable[i]
	}
	if l.DefaultBlockedReason != PythonMountBlockedNone {
		return nil
	}
	kind := PythonMountProject
	if !hasProject {
		kind = PythonMountScratch
	}
	if i := slices.IndexFunc(l.Usable, func(e PythonMountEntry) bool { return e.Kind == kind }); i >= 0 {
		return &l.Usable[i]
	}
	return nil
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
