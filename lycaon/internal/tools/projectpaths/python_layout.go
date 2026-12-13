package projectpaths

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolrejection"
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

// PythonBoundTarget carries the four distinct values bound once at the tool
// boundary for a cwd or script field: submitted operand, logical guest path,
// canonical document target, and backing entry identity for revalidation.
type PythonBoundTarget struct {
	Submitted       string
	GuestPath       string
	RootID          string
	Branch          string
	RelPath         string
	BackingDir      string
	BackingIdentity string
	EntryKind       PythonMountKind
	IsDir           bool
}

// BuildPythonLayout constructs the caller's immutable Python invocation layout
// from attached/draft roots and session scratch/output areas.
func BuildPythonLayout(tc tools.ToolContext, readOnly bool) PythonLayout {
	active, _ := projectroot.ActiveRoot(tc.Source.Roots, tc.Source.ActiveRootID)
	raw := make([]PythonMountEntry, 0, len(tc.Source.Roots)+2)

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
	return layout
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

// PythonRequiresCWDBinding reports whether a Python invocation must bind a
// workspace working directory. Truly rootless invocations (no configured
// project roots, no explicit cwd, no script) and help/pip queries do not
// require a workspace cwd.
func PythonRequiresCWDBinding(tc tools.ToolContext, layout PythonLayout, rawCWD, script string, isHelpOrPip bool) bool {
	if rawCWD != "" || script != "" {
		return true
	}
	if isHelpOrPip {
		return false
	}
	return layout.DefaultEntry != nil || len(tc.Source.Roots) > 0
}

// BindPythonCWD validates and binds a Python cwd field against layout.
func BindPythonCWD(ctx context.Context, tc tools.ToolContext, layout PythonLayout, rawCWD string) (PythonBoundTarget, error) {
	if reject := tools.ValidateRootsCurrent(tc); reject != nil {
		return PythonBoundTarget{}, reject
	}
	if err := tools.ValidateWorkerBranch(ctx, tc); err != nil {
		return PythonBoundTarget{}, err
	}

	if rawCWD == "" || rawCWD == "." || rawCWD == "./" {
		if layout.DefaultEntry == nil {
			return PythonBoundTarget{}, &toolrejection.ToolReject{
				Code: "CWD_OUT_OF_SCOPE",
				Data: map[string]any{"cwd": rawCWD, "tool": "python"},
			}
		}
		return validatePythonDirTarget(rawCWD, *layout.DefaultEntry, "")
	}

	entry, rel, reason, err := resolvePythonField(tc, layout, nil, rawCWD, false)
	if err != nil {
		return PythonBoundTarget{}, err
	}
	if reason != "" {
		return PythonBoundTarget{}, &toolrejection.ToolReject{
			Code: "CWD_OUT_OF_SCOPE",
			Data: map[string]any{"cwd": rawCWD, "tool": "python"},
		}
	}
	return validatePythonDirTarget(rawCWD, entry, rel)
}

// PythonBoundInvocation preserves the bound cwd and optional script identity
// captured before approval pause so execution revalidates the exact reviewed
// targets without silently running a replaced file or switched branch.
type PythonBoundInvocation struct {
	CWD       PythonBoundTarget
	HasCWD    bool
	Script    PythonBoundTarget
	HasScript bool
}

// BindPythonScript validates and binds a Python script field relative to an
// already-bound cwd using metadata-only confined resolution (never reading
// script bytes).
func BindPythonScript(ctx context.Context, tc tools.ToolContext, layout PythonLayout, boundCWD PythonBoundTarget, rawScript string) (PythonBoundTarget, error) {
	if reject := tools.ValidateRootsCurrent(tc); reject != nil {
		return PythonBoundTarget{}, reject
	}
	if err := tools.ValidateWorkerBranch(ctx, tc); err != nil {
		return PythonBoundTarget{}, err
	}
	if rawScript == "" {
		return PythonBoundTarget{}, toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{"reason": "script must not be empty", "tool": "python"})
	}

	entry, rel, reason, err := resolvePythonField(tc, layout, &boundCWD, rawScript, true)
	if err != nil {
		return PythonBoundTarget{}, err
	}
	if reason != "" {
		return PythonBoundTarget{}, toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{
			"reason": "This script path is unavailable in the Python view. Use a host file operation.",
			"tool":   "python",
		})
	}
	guestPath := joinGuestPosix(entry.LogicalDir, rel)
	backingID, mode, probeErr := probeConfinedEntryIdentity(entry, rel)
	if probeErr != nil {
		// Only fall back to unsaved editor metadata when the backing file is
		// genuinely absent on disk (never masking confinement or access errors).
		hasDraft := false
		if errors.Is(probeErr, fs.ErrNotExist) && tc.Source.EditorDocuments != nil && entry.Kind == PythonMountProject {
			if branch, berr := tc.SourceBranch(entry.RootID); berr == nil {
				_ = tc.Source.EditorDocuments.VisitUnsavedDocuments(ctx, tc.Identity.ProjectID, branch, entry.RootID, rel, false, func(st tools.EditorDocumentState) error {
					if st.RootID == entry.RootID && st.Path == rel && st.ID != "" {
						hasDraft = true
						backingID = "editor:" + st.ID + ":" + strconv.FormatInt(st.Revision, 10)
					}
					return nil
				})
			}
		}
		if !hasDraft {
			return PythonBoundTarget{}, toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{
				"reason": "script path does not exist in admitted Python view: " + rawScript,
				"tool":   "python",
			})
		}
	} else if !mode.IsRegular() {
		return PythonBoundTarget{}, toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{
			"reason": "script path is not a regular file: " + rawScript,
			"tool":   "python",
		})
	}
	return PythonBoundTarget{
		Submitted:       rawScript,
		GuestPath:       guestPath,
		RootID:          entry.RootID,
		Branch:          entry.Branch,
		RelPath:         rel,
		BackingDir:      entry.PhysicalDir,
		BackingIdentity: backingID,
		EntryKind:       entry.Kind,
		IsDir:           false,
	}, nil
}

// RevalidatePythonBoundTarget verifies that a previously bound target still
// resolves to the same root, branch, type, and lossless backing identity
// before execution.
func RevalidatePythonBoundTarget(ctx context.Context, tc tools.ToolContext, layout PythonLayout, bound PythonBoundTarget) error {
	if reject := tools.ValidateRootsCurrent(tc); reject != nil {
		return reject
	}
	if err := tools.ValidateWorkerBranch(ctx, tc); err != nil {
		return err
	}
	if bound.BackingIdentity == "" {
		return toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{
			"reason": "bound path is missing backing identity",
			"tool":   "python",
		})
	}
	entry, rel, ok := layout.MatchAbsolute(bound.GuestPath)
	if !ok || entry.RootID != bound.RootID || entry.Branch != bound.Branch || rel != bound.RelPath {
		if bound.IsDir {
			return &toolrejection.ToolReject{
				Code: "CWD_OUT_OF_SCOPE",
				Data: map[string]any{"cwd": bound.Submitted, "tool": "python"},
			}
		}
		return toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{
			"reason": "bound path changed between approval and execution",
			"tool":   "python",
		})
	}
	if strings.HasPrefix(bound.BackingIdentity, "editor:") {
		if tc.Source.EditorDocuments == nil {
			return toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{
				"reason": "bound editor script is no longer available",
				"tool":   "python",
			})
		}
		branch, berr := tc.SourceBranch(entry.RootID)
		if berr != nil {
			return toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{
				"reason": "bound editor branch changed between approval and execution",
				"tool":   "python",
			})
		}
		curID := ""
		_ = tc.Source.EditorDocuments.VisitUnsavedDocuments(ctx, tc.Identity.ProjectID, branch, entry.RootID, rel, false, func(st tools.EditorDocumentState) error {
			if st.RootID == entry.RootID && st.Path == rel && st.ID != "" {
				curID = "editor:" + st.ID + ":" + strconv.FormatInt(st.Revision, 10)
			}
			return nil
		})
		if curID == "" || curID != bound.BackingIdentity {
			return toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{
				"reason": "bound editor script changed between approval and execution",
				"tool":   "python",
			})
		}
		return nil
	}
	curID, curMode, err := probeConfinedEntryIdentity(entry, rel)
	if err != nil || curID == "" || curID != bound.BackingIdentity {
		return toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{
			"reason": "bound path changed between approval and execution",
			"tool":   "python",
		})
	}
	if bound.IsDir {
		if !curMode.IsDir() {
			return toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{
				"reason": "bound cwd is no longer a directory",
				"tool":   "python",
			})
		}
	} else if !curMode.IsRegular() {
		return toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{
			"reason": "bound script is no longer a regular file",
			"tool":   "python",
		})
	}
	return nil
}

func probeConfinedEntryIdentity(entry PythonMountEntry, rel string) (string, fs.FileMode, error) {
	rootDir := filepath.FromSlash(entry.LogicalDir)
	if entry.PhysicalDir != "" {
		rootDir = filepath.FromSlash(entry.PhysicalDir)
	}
	rr, err := fseffect.OpenReadRoot(rootDir)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = rr.Close() }()
	targetRel := "."
	if rel != "" {
		targetRel = filepath.FromSlash(rel)
	}
	info, err := rr.Stat(targetRel, true, nil)
	if err != nil {
		return "", 0, err
	}
	if !info.POSIX && info.Inode == 0 {
		return "", info.Mode, nil
	}
	id := strconv.FormatUint(info.Device, 10) + ":" + strconv.FormatUint(info.Inode, 10)
	return id, info.Mode, nil
}

func validatePythonDirTarget(submitted string, entry PythonMountEntry, rel string) (PythonBoundTarget, error) {
	guestPath := joinGuestPosix(entry.LogicalDir, rel)
	if pythonruntime.IsReservedGuestPath(guestPath) {
		return PythonBoundTarget{}, &toolrejection.ToolReject{
			Code: "CWD_OUT_OF_SCOPE",
			Data: map[string]any{"cwd": submitted, "tool": "python"},
		}
	}
	backingID, mode, err := probeConfinedEntryIdentity(entry, rel)
	if err != nil || !mode.IsDir() {
		return PythonBoundTarget{}, &toolrejection.ToolReject{
			Code: "CWD_NOT_DIRECTORY",
			Data: map[string]any{"cwd": submitted, "tool": "python"},
		}
	}
	return PythonBoundTarget{
		Submitted:       submitted,
		GuestPath:       guestPath,
		RootID:          entry.RootID,
		Branch:          entry.Branch,
		RelPath:         rel,
		BackingDir:      entry.PhysicalDir,
		BackingIdentity: backingID,
		EntryKind:       entry.Kind,
		IsDir:           true,
	}, nil
}

func resolvePythonField(tc tools.ToolContext, layout PythonLayout, baseCWD *PythonBoundTarget, raw string, forScript bool) (PythonMountEntry, string, string, error) {
	// Leading "./" selects an ordinary literal filename relative to cwd even
	// when its next component begins with "@" or "$".
	if strings.HasPrefix(raw, "./") {
		return resolveRelativePythonField(layout, baseCWD, strings.TrimPrefix(raw, "./"))
	}

	// Variable expansion: $name[/sub] or ${name}[/sub].
	if strings.HasPrefix(raw, "$") {
		return resolveVariablePythonField(tc, layout, raw, forScript)
	}

	// Explicit label addressing: @label[/sub].
	if strings.HasPrefix(raw, "@") {
		return resolveLabelPythonField(layout, raw, forScript)
	}

	// Absolute host path.
	if strings.HasPrefix(raw, "/") {
		cleaned := normalizeGuestPosix(raw)
		if pythonruntime.IsReservedGuestPath(cleaned) || layout.IsBlockedPath(cleaned) {
			return PythonMountEntry{}, "", "unavailable", nil
		}
		entry, rel, ok := layout.MatchAbsolute(cleaned)
		if !ok {
			if forScript {
				return PythonMountEntry{}, "", "outside", nil
			}
			return PythonMountEntry{}, "", "outside", nil
		}
		return entry, rel, "", nil
	}

	// Unqualified relative operand.
	return resolveRelativePythonField(layout, baseCWD, raw)
}

func resolveVariablePythonField(tc tools.ToolContext, layout PythonLayout, raw string, forScript bool) (PythonMountEntry, string, string, error) {
	varName, sub, ok := splitLeadingVariable(raw)
	if !ok {
		if forScript {
			return PythonMountEntry{}, "", "", toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{"reason": "invalid folder variable: " + raw, "tool": "python"})
		}
		return PythonMountEntry{}, "", "outside", nil
	}
	// Check usable entries first (variables are case-sensitive).
	for _, e := range layout.Usable {
		if e.Variable == varName {
			return bindRootedSubpath(layout, e, sub)
		}
	}
	// Check if the variable matched a blocked (reserved/ambiguous) entry.
	for _, e := range layout.Entries {
		if e.Variable == varName && !e.Usable {
			return PythonMountEntry{}, "", "unavailable", nil
		}
	}
	// Delegate to projectroot for retired/unknown error messages.
	if _, matched, err := projectroot.ExpandVariableAddress(tc.Source.Roots, raw); matched && err != nil {
		if forScript {
			return PythonMountEntry{}, "", "", toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{"reason": err.Error(), "tool": "python"})
		}
		return PythonMountEntry{}, "", "outside", nil
	}
	if forScript {
		return PythonMountEntry{}, "", "", toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{"reason": "unknown folder variable: $" + varName, "tool": "python"})
	}
	return PythonMountEntry{}, "", "outside", nil
}

func resolveLabelPythonField(layout PythonLayout, raw string, forScript bool) (PythonMountEntry, string, string, error) {
	rest := strings.TrimPrefix(raw, "@")
	label, sub, _ := strings.Cut(rest, "/")
	for _, e := range layout.Usable {
		if strings.EqualFold(e.Label, label) {
			return bindRootedSubpath(layout, e, sub)
		}
	}
	for _, e := range layout.Entries {
		if strings.EqualFold(e.Label, label) && !e.Usable {
			return PythonMountEntry{}, "", "unavailable", nil
		}
	}
	if forScript {
		return PythonMountEntry{}, "", "", toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{"reason": "unknown root label: " + label, "tool": "python"})
	}
	return PythonMountEntry{}, "", "outside", nil
}

func bindRootedSubpath(layout PythonLayout, entry PythonMountEntry, sub string) (PythonMountEntry, string, string, error) {
	rel, ok := cleanConfinedSubpath(sub)
	if !ok {
		return PythonMountEntry{}, "", "outside", nil
	}
	guestPath := joinGuestPosix(entry.LogicalDir, rel)
	if pythonruntime.IsReservedGuestPath(guestPath) || layout.IsBlockedPath(guestPath) {
		return PythonMountEntry{}, "", "unavailable", nil
	}
	// If a more specific nested mount covers this subpath, select it so nested
	// authority (e.g. read-only output or nested root) is preserved.
	if nested, nestedRel, matched := layout.MatchAbsolute(guestPath); matched {
		return nested, nestedRel, "", nil
	}
	return entry, rel, "", nil
}

func resolveRelativePythonField(layout PythonLayout, baseCWD *PythonBoundTarget, relRaw string) (PythonMountEntry, string, string, error) {
	var baseGuest string
	if baseCWD != nil && baseCWD.GuestPath != "" {
		baseGuest = baseCWD.GuestPath
	} else if layout.DefaultEntry != nil {
		baseGuest = layout.DefaultEntry.LogicalDir
	} else {
		return PythonMountEntry{}, "", "outside", nil
	}
	joined := normalizeGuestPosix(path.Join(baseGuest, relRaw))
	if pythonruntime.IsReservedGuestPath(joined) || layout.IsBlockedPath(joined) {
		return PythonMountEntry{}, "", "unavailable", nil
	}
	entry, rel, ok := layout.MatchAbsolute(joined)
	if !ok {
		return PythonMountEntry{}, "", "outside", nil
	}
	return entry, rel, "", nil
}

func splitLeadingVariable(raw string) (name, sub string, ok bool) {
	if !strings.HasPrefix(raw, "$") {
		return "", "", false
	}
	rest := raw[1:]
	if strings.HasPrefix(rest, "{") {
		end := strings.IndexByte(rest, '}')
		if end <= 1 {
			return "", "", false
		}
		name = rest[1:end]
		after := rest[end+1:]
		if after == "" {
			return name, "", true
		}
		if !strings.HasPrefix(after, "/") {
			return "", "", false
		}
		return name, strings.TrimPrefix(after, "/"), true
	}
	name, sub, _ = strings.Cut(rest, "/")
	if name == "" {
		return "", "", false
	}
	return name, sub, true
}

func cleanConfinedSubpath(sub string) (string, bool) {
	if sub == "" || sub == "." {
		return "", true
	}
	cleaned := path.Clean(sub)
	if cleaned == "." {
		return "", true
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	return cleaned, true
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
