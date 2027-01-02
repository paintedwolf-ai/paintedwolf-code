package projectpaths

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
)

// Resolved anchors a model path under an attached or approved root.
type Resolved struct {
	Abs         string
	DisplayPath string
	ScopeRel    string
	Root        projectroot.RootRef
	// External identifies host data, scratch and approved paths outside attached roots.
	External bool
	// Compressed marks host data that requires transparent decompression.
	Compressed bool
	// ToolOutput identifies retained observations under the host's spill roots.
	ToolOutput bool
}

// EffectLocation returns descriptor-relative path authority. ScopeRel is empty
// for the root folder itself of a worker, the scratch area or an outside grant.
func (r Resolved) EffectLocation() fseffect.Location {
	rel := r.ScopeRel
	if rel == "" {
		rel = "."
	}
	return fseffect.Location{Root: r.Root.Path, Rel: filepath.FromSlash(rel)}
}

// controlPlaneReject refuses an absolute or resolved path inside the host state
// with the approval gate's code.
func controlPlaneReject(tctx tools.ToolContext, modelPath string, op sandbox.PathOp) *toolrejection.ToolReject {
	abs := modelPath
	if abs == "" || !filepath.IsAbs(abs) {
		return nil
	}
	if !confine.ControlPlanePathDenied(abs, op != sandbox.PathOpRead, tctx.Host.SessionScratchDir, tctx.Host.SessionOutputDir) {
		return nil
	}
	abs = filepath.Clean(filepath.FromSlash(fspath.CanonicalPath(abs)))
	mode := "read"
	if op != sandbox.PathOpRead {
		mode = "write"
	}
	return &toolrejection.ToolReject{
		Code: policycode.SandboxControlPlaneDenied,
		Data: map[string]any{"path": filepath.ToSlash(abs), "mode": mode,
			"exact_read_asks": op == sandbox.PathOpRead && confine.ExactReadAsks(abs, tctx.Host.SessionScratchDir, tctx.Host.SessionOutputDir)},
	}
}

// ResolveRead resolves modelPath for read/discovery tools and enforces read scope.
func ResolveRead(ctx context.Context, b *sandbox.Boundary, tctx tools.ToolContext, modelPath string) (Resolved, error) {
	return resolve(ctx, b, tctx, modelPath, sandbox.PathOpRead)
}

// ResolveWrite enforces the shared mutation boundary.
func ResolveWrite(ctx context.Context, b *sandbox.Boundary, tctx tools.ToolContext, modelPath string) (Resolved, error) {
	resolved, err := resolveMutationScope(ctx, b, tctx, modelPath)
	if err != nil {
		return Resolved{}, err
	}
	RecordResolvedMutation(ctx, tctx, resolved)
	return resolved, nil
}

// BlockedParent says how a path resolves below a file or link that stands where
// it needs a folder.
type BlockedParent struct {
	// Replaced names that file or link when the effect never follows it. The
	// path resolves under its folder; its own entry is admitted separately.
	Replaced string
	// Allow resolves, checks and records the nearest regular file in the way when
	// the path itself cannot be resolved.
	Allow bool
}

// ResolveWriteRootRelative resolves relPath relative to the call's HostWriteRoot
// by resolving its parent folder with all write-scope checks, appending the
// final path name without following it, naming the entry in that same root, and
// running the optional profile-scope check on that exact path. A link on the way
// is replaced by the write, so what it leads to is not judged.
func ResolveWriteRootRelative(
	ctx context.Context,
	b *sandbox.Boundary,
	tctx tools.ToolContext,
	relPath string,
	blocked BlockedParent,
	check func(Resolved) error,
) (Resolved, error) {
	if sandbox.HasParentTraversal(relPath) {
		return Resolved{}, mapResolveErr(tctx, fmt.Errorf("%w: %q", projectroot.ErrPathEscape, relPath), relPath)
	}
	if strings.ContainsRune(relPath, 0) {
		return Resolved{}, fmt.Errorf("path contains NUL byte")
	}
	writeRoot := tools.HostWriteRoot(tctx)
	if writeRoot == "" {
		return Resolved{}, noRootsReject()
	}
	cleanRel := filepath.ToSlash(filepath.Clean(relPath))
	if cleanRel == "" || cleanRel == "." || cleanRel == "/" || strings.HasPrefix(cleanRel, "../") || cleanRel == ".." {
		return Resolved{}, mapResolveErr(tctx, fmt.Errorf("%w: %q", projectroot.ErrPathEscape, relPath), relPath)
	}
	if class, denied := repositoryMetadataClass(cleanRel); denied {
		return Resolved{}, gitInternalsWriteReject(relPath, class)
	}
	branch := strings.TrimSpace(tctx.Source.WorkerBranchRoot) != ""
	root := projectroot.RootRef{ID: projectroot.WorkerBranchRootID, Path: writeRoot, IsPrimary: true}
	if !branch {
		active, err := projectroot.ActiveRoot(tctx.Source.Roots, tctx.Source.ActiveRootID)
		if err != nil {
			return Resolved{}, err
		}
		root = active
	}
	resolveEntry := func(entryRel, blocker string) (Resolved, error) {
		parentRel := filepath.ToSlash(filepath.Dir(entryRel))
		if blocker != "" {
			parentRel = filepath.ToSlash(filepath.Dir(blocker))
		}
		parentAbs := writeRoot
		if parentRel != "." {
			parentAbs = filepath.Join(writeRoot, filepath.FromSlash(parentRel))
		}
		if _, err := resolveWriteScope(ctx, b, tctx, parentAbs); err != nil {
			return Resolved{}, err
		}
		child := unfollowedEntry(tctx, writeRoot, root, entryRel)
		if reject := currentRootReject(tctx, root, child.Abs); reject != nil {
			return Resolved{}, reject
		}
		if branch && len(tctx.Source.Roots) > 1 && projectroot.IsRootScopedBranchRel(child.ScopeRel) {
			if _, ok := projectroot.RootForBranchRel(tctx.Source.Roots, child.ScopeRel); !ok {
				return Resolved{}, rootResolveErr(tctx, fmt.Errorf("%w: branch location %q does not match an attached root", projectroot.ErrUnknownRootLabel, relPath), relPath)
			}
		}
		if reject := controlPlaneReject(tctx, child.Abs, sandbox.PathOpWrite); reject != nil {
			return Resolved{}, reject
		}
		if settingsoverlay.IsRecoveryRelPath(child.ScopeRel) || settingsoverlay.HasRecoverySegment(child.Abs) {
			return Resolved{}, appStorageReject(relPath)
		}
		if class, denied := repositoryMetadataClass(child.ScopeRel); denied {
			return Resolved{}, gitInternalsWriteReject(child.DisplayPath, class)
		}
		var err error
		if blocker == "" {
			err = checkUnfollowedEntry(ctx, tctx, child)
		} else if tctx.Host.Databases.Protects(child.Abs) {
			err = DatabasePrivateRefusal(tctx, nil, child.DisplayPath)
		}
		if err != nil {
			return Resolved{}, err
		}
		if check != nil {
			if err := check(child); err != nil {
				return Resolved{}, err
			}
		}
		RecordResolvedMutation(ctx, tctx, child)
		return child, nil
	}
	resolved, err := resolveEntry(cleanRel, blocked.Replaced)
	if err == nil || !blocked.Allow {
		return resolved, err
	}
	for ancestor := filepath.ToSlash(filepath.Dir(cleanRel)); ancestor != "." && ancestor != "/" && ancestor != ""; ancestor = filepath.ToSlash(filepath.Dir(ancestor)) {
		ancestorAbs := filepath.Join(writeRoot, filepath.FromSlash(ancestor))
		info, lerr := os.Lstat(ancestorAbs)
		if lerr != nil || info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
			continue
		}
		if _, ancestorErr := resolveEntry(ancestor, ""); ancestorErr != nil {
			return Resolved{}, ancestorErr
		}
		return unfollowedEntry(tctx, writeRoot, root, cleanRel), nil
	}
	return Resolved{}, err
}

// unfollowedEntry names writtenRel in the call's own folder. Its root, path,
// scope and display all name that place, also when the entry lies in another
// attached folder that this one contains.
func unfollowedEntry(tctx tools.ToolContext, writeRoot string, root projectroot.RootRef, writtenRel string) Resolved {
	scopeRel := filepath.ToSlash(filepath.Clean(writtenRel))
	baseRoot := writeRoot
	if canonical := fspath.CanonicalPath(writeRoot); canonical != "" {
		baseRoot = filepath.FromSlash(canonical)
	}
	return Resolved{
		Abs:         filepath.Join(baseRoot, filepath.FromSlash(scopeRel)),
		DisplayPath: QualifyAbs(tctx, root, filepath.Join(root.Path, filepath.FromSlash(scopeRel))),
		ScopeRel:    scopeRel,
		Root:        root,
		External:    root.External,
	}
}

// ResolveReview resolves a path inside the attached roots that the caller may
// both read and write. It records no edit.
func ResolveReview(ctx context.Context, b *sandbox.Boundary, tctx tools.ToolContext, modelPath string) (Resolved, error) {
	resolved, err := resolveMutationScope(ctx, b, tctx, modelPath)
	if err != nil {
		return Resolved{}, err
	}
	if resolved.External {
		return Resolved{}, mapResolveErr(tctx, fmt.Errorf("%w: %q", projectroot.ErrPathEscape, modelPath), modelPath)
	}
	if _, err := ResolveRead(ctx, b, tctx, modelPath); err != nil {
		return Resolved{}, err
	}
	return resolved, nil
}

// ResolveReviewEntry is ResolveReview for a place whose own entry counts, as in
// the Git index. A symbolic link there is not followed, so it can lead nowhere,
// and the index can still hold an entry whose folder has become a file.
func ResolveReviewEntry(ctx context.Context, b *sandbox.Boundary, tctx tools.ToolContext, modelPath string) (Resolved, error) {
	folder, err := ResolveReview(ctx, b, tctx, filepath.Dir(modelPath))
	if err == nil {
		name := filepath.Base(modelPath)
		if info, err := os.Lstat(filepath.Join(folder.Abs, name)); err == nil && info.Mode()&os.ModeSymlink != 0 {
			if entry := ChildResolved(tctx, folder, name); !IsSpecialMutationRel(entry.ScopeRel) {
				if err := ReachedEntryReject(entry, modelPath); err != nil {
					return Resolved{}, err
				}
				return entry, checkUnfollowedEntry(ctx, tctx, entry)
			}
		}
	}
	resolved, err := ResolveReview(ctx, b, tctx, modelPath)
	if errors.Is(err, syscall.ENOTDIR) {
		return belowFile(ctx, b, tctx, modelPath)
	}
	return resolved, err
}

// belowFile is the place of an entry whose folder has become a file. Nothing
// can lie there, so the limits of that file decide about it.
func belowFile(ctx context.Context, b *sandbox.Boundary, tctx tools.ToolContext, modelPath string) (Resolved, error) {
	above := filepath.Dir(modelPath)
	file, err := ResolveReview(ctx, b, tctx, above)
	if errors.Is(err, syscall.ENOTDIR) && above != filepath.Dir(above) {
		file, err = belowFile(ctx, b, tctx, above)
	}
	if err != nil {
		return Resolved{}, err
	}
	entry := ChildResolved(tctx, file, filepath.Base(modelPath))
	return entry, ReachedEntryReject(entry, modelPath)
}

// resolveMutationScope resolves a write that follows the links above the entry.
func resolveMutationScope(ctx context.Context, b *sandbox.Boundary, tctx tools.ToolContext, modelPath string) (Resolved, error) {
	resolved, err := resolveWriteScope(ctx, b, tctx, modelPath)
	if err != nil {
		return Resolved{}, err
	}
	if err := ReachedEntryReject(resolved, modelPath); err != nil {
		return Resolved{}, err
	}
	return resolved, nil
}

func resolveWriteScope(ctx context.Context, b *sandbox.Boundary, tctx tools.ToolContext, modelPath string) (Resolved, error) {
	if class, denied := repositoryMetadataClass(modelPath); denied {
		return Resolved{}, gitInternalsWriteReject(modelPath, class)
	}
	resolved, err := resolve(ctx, b, tctx, modelPath, sandbox.PathOpWrite)
	if err != nil {
		return Resolved{}, err
	}
	if err := checkResolvedLink(ctx, tctx, resolved); err != nil {
		return Resolved{}, err
	}
	// Resolution can expose repository metadata hidden by its input spelling.
	place := resolved.ScopeRel
	if resolved.External {
		place = resolved.Abs
	}
	if class, denied := repositoryMetadataClass(place); denied {
		return Resolved{}, gitInternalsWriteReject(resolved.DisplayPath, class)
	}
	return resolved, nil
}

// ReachedEntryReject refuses a write to an entry that a linked folder puts into
// repository metadata or the recovery store. The entry itself may be a link,
// which a write can replace or remove.
func ReachedEntryReject(resolved Resolved, modelPath string) error {
	folder := fspath.CanonicalPath(filepath.Dir(resolved.Abs))
	if folder == "" {
		return nil
	}
	place := filepath.Join(filepath.FromSlash(folder), filepath.Base(resolved.Abs))
	if root := fspath.CanonicalPath(resolved.Root.Path); root != "" {
		if rel, err := filepath.Rel(filepath.FromSlash(root), place); err == nil && filepath.IsLocal(rel) {
			place = rel
		}
	}
	if class, denied := repositoryMetadataClass(place); denied {
		return gitInternalsWriteReject(resolved.DisplayPath, class)
	}
	if settingsoverlay.HasRecoverySegment(place) {
		return appStorageReject(modelPath)
	}
	return nil
}

// ChildResolved derives a child path under an already-resolved directory.
func ChildResolved(tctx tools.ToolContext, parent Resolved, rel string) Resolved {
	abs := filepath.Join(parent.Abs, rel)
	scopeRel := projectroot.ScopeRel(parent.Root, abs)
	child := parent
	child.Abs, child.DisplayPath, child.ScopeRel = abs, QualifyAbs(tctx, parent.Root, abs), scopeRel
	return child
}

// IsSpecialMutationRel reports whether rel names repository metadata or recovery paths.
func IsSpecialMutationRel(rel string) bool {
	if _, denied := repositoryMetadataClass(rel); denied {
		return true
	}
	return settingsoverlay.IsRecoveryRelPath(rel) || settingsoverlay.HasRecoverySegment(rel)
}

// RecordResolvedMutation records a primary-tree write for an already-resolved path.
func RecordResolvedMutation(ctx context.Context, tctx tools.ToolContext, resolved Resolved) {
	if tctx.Source.MutationRecorder == nil || resolved.External || resolved.Root.External || strings.TrimSpace(tctx.Source.WorkerBranchRoot) != "" {
		return
	}
	rel := resolved.ScopeRel
	if rel == "" {
		return
	}
	tctx.Source.MutationRecorder.RecordPrimaryMutation(ctx, tctx.Identity.SessionID, resolved.Root.ID, rel)
}

// repositoryMetadataClass names the .git content native tools never write;
// Git's own operations change it. Credential files are not refused here: their
// writes reach the approval gate as protected subjects.
func repositoryMetadataClass(path string) (string, bool) {
	if class, denied, _ := tools.CheckNativeGitMetadataPath(path, true); denied {
		return class, true
	}
	if tools.IsRepositoryMetadataPath(path) {
		return "metadata", true
	}
	return "", false
}

// WriteRefusal is the refusal of a write into repository metadata or the
// recovery store, which no answer lifts. Any other path has none.
func WriteRefusal(tctx tools.ToolContext, modelPath string) error {
	names := []string{modelPath}
	if path, err := tools.ApprovalFilePath(tctx, modelPath); err == nil {
		path = fspath.CanonicalPath(path)
		inside := false
		for _, root := range workspaceRoots(tctx) {
			if rel, err := filepath.Rel(fspath.CanonicalPath(root), path); err == nil && filepath.IsLocal(rel) {
				names, inside = append(names, rel), true
			}
		}
		if !inside {
			names = append(names, path)
		}
	}
	for _, name := range names {
		if class, denied := repositoryMetadataClass(name); denied {
			return gitInternalsWriteReject(modelPath, class)
		}
		if settingsoverlay.HasRecoverySegment(name) {
			return appStorageReject(modelPath)
		}
	}
	return nil
}

func gitInternalsWriteReject(path, class string) error {
	return &toolrejection.ToolReject{
		Code: policycode.GitInternalsWriteDenied,
		Data: map[string]any{"path": filepath.ToSlash(strings.TrimSpace(path)), "class": class},
	}
}

func workspaceRoots(tctx tools.ToolContext) []string {
	out := make([]string, 0, len(tctx.Source.Roots))
	for _, r := range tctx.Source.Roots {
		if p := strings.TrimSpace(r.Path); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func resolve(ctx context.Context, b *sandbox.Boundary, tctx tools.ToolContext, modelPath string, op sandbox.PathOp) (Resolved, error) {
	if reject := tools.ValidateAttachedRootsForAction(actionRootPaths(tctx)); reject != nil {
		return Resolved{}, reject
	}
	return resolveUnderAdmittedRoots(ctx, b, tctx, modelPath, op)
}

// resolveUnderAdmittedRoots applies the per-path rules once the call's
// attached roots are known to be admissible.
func resolveUnderAdmittedRoots(ctx context.Context, b *sandbox.Boundary, tctx tools.ToolContext, modelPath string, op sandbox.PathOp) (Resolved, error) {
	if op == sandbox.PathOpRead {
		if hostResolved, ok, err := resolveHostDataRead(tctx, modelPath); ok || err != nil {
			return hostResolved, err
		}
	}
	// Scratch is the session's own folder, not project state, so a worker
	// without a branch writes there too.
	if scratchResolved, ok, err := resolveSessionArea(ctx, b, tctx, modelPath, op); ok || err != nil {
		if err != nil {
			return Resolved{}, mapResolveErr(tctx, err, modelPath)
		}
		return scratchResolved, nil
	}
	if reject := staleVariableReject(tctx, modelPath); reject != nil {
		return Resolved{}, reject
	}
	if op != sandbox.PathOpRead && tctx.Source.ReadOnly {
		return Resolved{}, readOnlyWriteReject(modelPath)
	}
	// A worker writes only its own branch, never without one.
	if op != sandbox.PathOpRead && strings.TrimSpace(tctx.Identity.WorkerJobID) != "" && strings.TrimSpace(tctx.Source.WorkerBranchRoot) == "" {
		return Resolved{}, workerWriteWithoutBranchReject(modelPath)
	}
	if branch := strings.TrimSpace(tctx.Source.WorkerBranchRoot); branch != "" {
		// Branch resolution can prepare the addressed path.
		if reject := controlPlaneReject(tctx, modelPath, op); reject != nil {
			return Resolved{}, reject
		}
		resolved, err := resolveUnderBranch(ctx, b, tctx, branch, modelPath, op)
		if err == nil {
			if reject := controlPlaneReject(tctx, resolved.Abs, op); reject != nil {
				return Resolved{}, reject
			}
			return resolved, nil
		}
		if op == sandbox.PathOpRead {
			if granted, ok := resolveGranted(tctx, modelPath, op); ok {
				return granted, nil
			}
		}
		return Resolved{}, err
	}
	if len(tctx.Source.Roots) == 0 {
		if reject := controlPlaneReject(tctx, modelPath, op); reject != nil {
			return Resolved{}, reject
		}
		return Resolved{}, noRootsReject()
	}
	abs, root, err := projectroot.ResolveAbs(tctx.Source.Roots, tctx.Source.ActiveRootID, modelPath)
	if err != nil {
		if reject := controlPlaneReject(tctx, modelPath, op); reject != nil {
			return Resolved{}, reject
		}
		if reject := declinedRootReject(tctx, modelPath, err); reject != nil {
			return Resolved{}, reject
		}
		// Grants are consulted only after attached roots decline the path.
		if granted, ok := resolveGranted(tctx, modelPath, op); ok {
			return granted, nil
		}
		if ordinary, ok, scopeErr := resolveFilesystemPath(ctx, b, tctx, modelPath, op); ok || scopeErr != nil {
			return ordinary, scopeErr
		}
		return Resolved{}, mapResolveErr(tctx, err, modelPath)
	}
	if reject := controlPlaneReject(tctx, abs, op); reject != nil {
		return Resolved{}, reject
	}
	placed, err := placeInFolder(tctx, root, abs, modelPath, op)
	if err != nil {
		return Resolved{}, err
	}
	scopeRel := placed.ScopeRel
	if b != nil {
		check := b.AssertPathAllowed(ctx, root.Path, scopeRel, op)
		if op == sandbox.PathOpRead {
			check = b.AssertReadScope(ctx, root.Path, scopeRel, tctx.ProfileID())
		}
		if errors.Is(check, sandbox.ErrPathEscape) {
			if granted, ok, err := resolveBeyondLink(tctx, abs, op); ok || err != nil {
				return granted, err
			}
		}
		if check != nil {
			return Resolved{}, mapResolveErr(tctx, check, modelPath)
		}
	}
	return placed, nil
}

// placeInFolder admits abs beneath an attached folder: the folder is still
// attached at its path, and the path holds no recovery data.
func placeInFolder(tctx tools.ToolContext, root projectroot.RootRef, abs, modelPath string, op sandbox.PathOp) (Resolved, error) {
	if reject := currentRootReject(tctx, root, abs); reject != nil {
		return Resolved{}, reject
	}
	scopeRel := projectroot.ScopeRel(root, abs)
	if settingsoverlay.IsRecoveryRelPath(scopeRel) || settingsoverlay.HasRecoverySegment(abs) {
		return Resolved{}, appStorageReject(modelPath)
	}
	if op == sandbox.PathOpRead && settingsoverlay.IsRecoveryOnlyDir(abs) {
		return Resolved{}, &os.PathError{Op: "stat", Path: modelPath, Err: os.ErrNotExist}
	}
	return Resolved{
		Abs:         abs,
		DisplayPath: projectroot.Qualify(tctx.Source.Roots, tctx.Source.ActiveRootID, root, abs),
		ScopeRel:    scopeRel,
		Root:        root,
	}, nil
}

func actionRootPaths(tctx tools.ToolContext) []string {
	if branch := strings.TrimSpace(tctx.Source.WorkerBranchRoot); branch != "" {
		return []string{branch}
	}
	return workspaceRoots(tctx)
}

// IsExactHostSpillRead identifies an absolute path resolved by this invocation's
// existing project spill namespace. The native file door still verifies the open.
func IsExactHostSpillRead(tc tools.ToolContext, path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	resolved, ok, err := resolveHostDataRead(tc, path)
	return err == nil && ok && resolved.Abs == path
}

// resolveHostDataRead exposes allowlisted host spill paths.
func resolveHostDataRead(tctx tools.ToolContext, modelPath string) (Resolved, bool, error) {
	host := strings.TrimSpace(tctx.Host.HostDataDir)
	if host == "" {
		return Resolved{}, false, nil
	}
	scopeRel, ok := tooloutput.AgentWireSpillScopeRel(host, modelPath)
	if !ok {
		return Resolved{}, false, nil
	}
	abs := filepath.Join(filepath.Clean(host), filepath.FromSlash(scopeRel))
	return Resolved{
		Abs:         abs,
		DisplayPath: "@" + projectroot.VirtualOutputLabel + "/" + scopeRel,
		ScopeRel:    scopeRel,
		Root:        projectroot.RootRef{ID: hostDataRootID, Path: filepath.Clean(host), IsPrimary: false},
		External:    true,
		Compressed:  tooloutput.IsBlobstoreCompressedRel(scopeRel),
		ToolOutput:  strings.HasPrefix(scopeRel, tooloutput.ToolOutputSpillDir+"/") || strings.HasPrefix(scopeRel, tooloutput.PromoteSpillDir+"/"),
	}, true, nil
}

func mapResolveErr(tctx tools.ToolContext, err error, modelPath string) error {
	if errors.Is(err, sandbox.ErrPathEscape) {
		return surveyPathEscapeReject(tctx, modelPath)
	}
	switch {
	case errors.Is(err, projectroot.ErrNoProjectRoots):
		return noRootsReject()
	case errors.Is(err, projectroot.ErrPathEscape):
		return surveyPathEscapeReject(tctx, modelPath)
	default:
		return err
	}
}

// surveyPathEscapeReject refuses a path outside the attached folders.
func surveyPathEscapeReject(tctx tools.ToolContext, modelPath string) error {
	place := projectroot.LeadsTo(tctx.Source.Roots, tctx.Source.ActiveRootID, modelPath)
	return pathEscapeReject(modelPath, place != "" && appStorage(tctx, place, false))
}

// appStorageReject refuses a path already found in the app's own storage,
// which its spelling need not show.
func appStorageReject(modelPath string) error { return pathEscapeReject(modelPath, true) }

// pathEscapeReject names the boundary in fixed copy: the reason never echoes
// err.Error(), whose payload can carry host absolute paths.
func pathEscapeReject(modelPath string, ownStorage bool) error {
	return &toolrejection.ToolReject{
		Code: policycode.SurveyPathEscape,
		Data: map[string]any{"path": modelPath, "app_storage": ownStorage, "reason": "path escapes the attached folders"},
	}
}

func noRootsReject() error {
	return &toolrejection.ToolReject{Code: policycode.ProjectHasNoRoots, Data: map[string]any{}}
}

func workerWriteWithoutBranchReject(path string) error {
	return &toolrejection.ToolReject{Code: policycode.WorkerWriteWithoutBranch, Data: map[string]any{"path": filepath.ToSlash(strings.TrimSpace(path))}}
}

func readOnlyWriteReject(path string) error {
	return &toolrejection.ToolReject{Code: policycode.ReadOnlyWriteDenied, Data: map[string]any{"path": filepath.ToSlash(strings.TrimSpace(path))}}
}

// QualifyAbs formats an absolute path with multi-root display qualifiers
// keyed on the session's active root.
func QualifyAbs(tctx tools.ToolContext, root projectroot.RootRef, abs string) string {
	if len(tctx.Source.Roots) == 0 {
		return abs
	}
	if root.ID == projectroot.WorkerBranchRootID {
		return projectroot.BranchDisplayPath(tctx.Source.Roots, tctx.Source.ActiveRootID, projectroot.ScopeRel(root, abs))
	}
	return projectroot.Qualify(tctx.Source.Roots, tctx.Source.ActiveRootID, root, abs)
}

// NamedFolder is a folder that the caller's programs find in an environment
// variable, and the directory that the variable names.
type NamedFolder struct {
	Root projectroot.RootRef
	Dir  string
}

// NamedFolders returns the caller's attached/draft folders that have an
// environment variable. Each directory follows the caller's own resolution
// (workers with a branch receive their branch directories) via
// tools.CallerRootDir. The outside namespace has no variable. Prompts list
// these folders and FolderVariables sets them.
func NamedFolders(tctx tools.ToolContext) []NamedFolder {
	folders := make([]NamedFolder, 0, len(tctx.Source.Roots))
	for _, r := range tctx.Source.Roots {
		if r.Outside || r.Path == "" || r.Variable == "" {
			continue
		}
		if dir, err := tools.CallerRootDir(tctx, r); err == nil {
			folders = append(folders, NamedFolder{Root: r, Dir: dir})
		}
	}
	return folders
}

// FolderVariables returns the environment variables of the caller's folders
// plus scratch and output.
func FolderVariables(tctx tools.ToolContext) map[string]string {
	folders := NamedFolders(tctx)
	vars := make(map[string]string, len(folders)+2)
	for _, folder := range folders {
		vars[folder.Root.Variable] = folder.Dir
	}
	if scratch := strings.TrimSpace(tctx.Host.SessionScratchDir); scratch != "" {
		vars[projectroot.VirtualScratchLabel] = filepath.Clean(scratch)
	}
	if output := strings.TrimSpace(tctx.Host.SessionOutputDir); output != "" {
		vars[projectroot.VirtualOutputLabel] = filepath.Clean(output)
	}
	if f := tctx.Host.Databases; f != nil {
		vars[f.Namespace()] = DatabaseDir(tctx)
	}
	return vars
}

// CommandCwd resolves a process directory within its attached root or session scratch.
func CommandCwd(ctx context.Context, tctx tools.ToolContext, cwdArg string) (abs, display string, err error) {
	if reject := tools.ValidateAttachedRootsForAction(actionRootPaths(tctx)); reject != nil {
		return "", "", reject
	}
	cwdClean := cwdArg
	if expanded, matched, expandErr := projectroot.ExpandVariableAddress(tctx.Source.Roots, cwdClean); matched {
		if expandErr != nil {
			return "", "", &toolrejection.ToolReject{
				Code: policycode.CwdOutOfScope,
				Data: map[string]any{"cwd": cwdArg},
			}
		}
		cwdClean = expanded
	}
	if area, _, _, session := sessionRel(tctx, cwdClean); session && area == projectroot.VirtualScratchLabel {
		return commandCwdInScratch(ctx, tctx, cwdClean)
	}
	if branch := strings.TrimSpace(tctx.Source.WorkerBranchRoot); branch != "" {
		return commandCwdUnderBranch(ctx, tctx, branch, cwdClean)
	}
	if len(tctx.Source.Roots) == 0 {
		return "", "", noRootsReject()
	}
	if cwdClean == "" {
		return tctx.ActiveRootPath(), ".", nil
	}
	resolved, root, resolveErr := projectroot.ResolveAbs(tctx.Source.Roots, tctx.Source.ActiveRootID, cwdClean)
	if resolveErr != nil {
		return "", "", &toolrejection.ToolReject{
			Code: policycode.CwdOutOfScope,
			Data: map[string]any{"cwd": cwdArg},
		}
	}
	info, statErr := os.Stat(resolved)
	if statErr != nil || !info.IsDir() {
		return "", "", &toolrejection.ToolReject{
			Code: policycode.CwdNotDirectory,
			Data: map[string]any{"cwd": cwdArg},
		}
	}
	return resolved, QualifyAbs(tctx, root, resolved), nil
}

// commandCwdInScratch runs a process in the session's scratch folder. A
// verification check never does: its receipt describes the project.
func commandCwdInScratch(ctx context.Context, tctx tools.ToolContext, cwdArg string) (abs, display string, err error) {
	if tctx.Execution.VerificationCheck {
		return "", "", &toolrejection.ToolReject{
			Code: policycode.CwdScratchNotVerification,
			Data: map[string]any{"cwd": cwdArg},
		}
	}
	res, _, err := resolveSessionArea(ctx, nil, tctx, cwdArg, sandbox.PathOpRead)
	if err != nil {
		var reject *toolrejection.ToolReject
		if errors.As(err, &reject) && reject.Code == policycode.SessionScratchUnavailable {
			return "", "", reject
		}
		return "", "", &toolrejection.ToolReject{
			Code: policycode.CwdOutOfScope,
			Data: map[string]any{"cwd": cwdArg},
		}
	}
	info, statErr := os.Stat(res.Abs)
	if statErr != nil || !info.IsDir() {
		return "", "", &toolrejection.ToolReject{
			Code: policycode.CwdNotDirectory,
			Data: map[string]any{"cwd": cwdArg},
		}
	}
	display = "$" + projectroot.VirtualScratchLabel
	if res.ScopeRel != "" {
		display += "/" + res.ScopeRel
	}
	return res.Abs, display, nil
}

// resolveSessionArea answers virtual and absolute names under the current
// session's host directories. Output is a read namespace, never a write root.
func resolveSessionArea(ctx context.Context, b *sandbox.Boundary, tctx tools.ToolContext, modelPath string, op sandbox.PathOp) (Resolved, bool, error) {
	area, rel, dir, addressed := sessionRel(tctx, modelPath)
	if !addressed {
		return Resolved{}, false, nil
	}
	if dir == "" {
		code := policycode.SessionScratchUnavailable
		if area == projectroot.VirtualOutputLabel {
			code = policycode.SessionOutputUnavailable
		}
		return Resolved{}, false, &toolrejection.ToolReject{Code: code, Data: map[string]any{"path": modelPath}}
	}
	if area == projectroot.VirtualOutputLabel && op != sandbox.PathOpRead {
		return Resolved{}, false, projectroot.ErrPathEscape
	}
	abs, err := projectroot.SessionPath(dir, rel)
	if err != nil {
		return Resolved{}, false, err
	}
	if !confine.PathAtOrUnder(fspath.CanonicalPath(abs), fspath.CanonicalPath(dir)) {
		return Resolved{}, false, projectroot.ErrPathEscape
	}
	scopeRel, err := filepath.Rel(filepath.Clean(dir), abs)
	if err != nil {
		return Resolved{}, false, err
	}
	scopeRel = filepath.ToSlash(scopeRel)
	display := "@" + area
	if scopeRel == "." {
		scopeRel = ""
	} else {
		display += "/" + scopeRel
	}
	rootID, compressed, toolOutput := area, false, area == projectroot.VirtualOutputLabel
	_, cleanVersionRel, versionKind := sourcerelations.ClassifyVersionPath(scopeRel)
	isVersionRead := toolOutput && op == sandbox.PathOpRead && versionKind != sourcerelations.VersionPathOutside
	if b != nil && !isVersionRead {
		if op == sandbox.PathOpRead {
			err = b.AssertReadScope(ctx, dir, scopeRel, tctx.ProfileID())
		} else {
			err = b.AssertPathAllowed(ctx, dir, scopeRel, op)
		}
		if err != nil {
			return Resolved{}, false, err
		}
	}
	if isVersionRead {
		if versionKind == sourcerelations.VersionPathReserved {
			return Resolved{}, true, &toolrejection.ToolReject{
				Code: policycode.ReadPathNotFound,
				Data: map[string]any{"path": display, "tool": "read"},
			}
		}
		// A version is authorized as the source file it holds, not as a file
		// in the output folder, so project read rules apply to its real path.
		auth := sourcerelations.ResolveVersionAuthority(ctx, b, tctx)
		if _, _, mErr := sourcerelations.MaterializeVersionFile(ctx, tctx, auth, dir, cleanVersionRel); mErr != nil {
			if vnr, ok := sourcerelations.IsVersionNotRetained(mErr); ok {
				vnr.Report(tctx)
				return Resolved{}, true, vnr.ToolReject("read")
			}
			if errors.Is(mErr, os.ErrNotExist) {
				// Reserve the versions folder against generic @output/ fallback so a
				// newly ineligible reader never reads a previously materialized file.
				return Resolved{}, true, &toolrejection.ToolReject{
					Code: policycode.ReadPathNotFound,
					Data: map[string]any{"path": display, "tool": "read"},
				}
			}
			return Resolved{}, true, mErr
		}
	}
	if area == projectroot.VirtualOutputLabel {
		if err := refuseReleasedOutput(ctx, tctx, abs, scopeRel, modelPath); err != nil {
			return Resolved{}, false, err
		}
	}
	if host := strings.TrimSpace(tctx.Host.HostDataDir); toolOutput && host != "" && dir == filepath.Clean(host) && tooloutput.IsAgentWireSpillRel(scopeRel) {
		// Spill files keep the host-data identity their bare spelling uses.
		rootID = hostDataRootID
		compressed = tooloutput.IsBlobstoreCompressedRel(scopeRel)
		toolOutput = strings.HasPrefix(scopeRel, tooloutput.ToolOutputSpillDir+"/") ||
			strings.HasPrefix(scopeRel, tooloutput.PromoteSpillDir+"/")
	}
	return Resolved{Abs: abs, DisplayPath: display, ScopeRel: scopeRel, Root: projectroot.RootRef{ID: rootID, Label: area, Path: filepath.Clean(dir)}, External: true, Compressed: compressed, ToolOutput: toolOutput}, true, nil
}

// refuseReleasedOutput tells a file that made room for newer output from one
// that never existed.
func refuseReleasedOutput(ctx context.Context, tc tools.ToolContext, abs, rel, modelPath string) error {
	if tc.Host.OutputReleased == nil {
		return nil
	}
	if _, err := os.Lstat(abs); !errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	released, err := tc.Host.OutputReleased(ctx, rel)
	if err != nil || !released {
		return err
	}
	return &toolrejection.ToolReject{Code: policycode.SessionOutputUnavailable, Data: map[string]any{"path": modelPath, "output_released": true}}
}

// sessionRel selects the host directory that owns an operand's exact path.
func sessionRel(tc tools.ToolContext, path string) (area, rel, dir string, ok bool) {
	if area, rel, ok = projectroot.SessionAddress(path); ok {
		dir = tc.Host.SessionScratchDir
		if area == projectroot.VirtualOutputLabel {
			dir = tc.Host.SessionOutputDir
			// Host spill paths share the @output namespace so spill files
			// resolve and display through one spelling.
			if host := strings.TrimSpace(tc.Host.HostDataDir); host != "" && tooloutput.IsAgentWireSpillRel(rel) {
				dir = filepath.Clean(host)
			}
		}
		return
	}
	// Operand whitespace is filename data.
	if !filepath.IsAbs(path) {
		return "", "", "", false
	}
	display, matched := tc.SessionAreas().DisplayAbs(fspath.CanonicalPath(path), "@")
	if !matched {
		return "", "", "", false
	}
	area, rel, ok = projectroot.SessionAddress(display)
	if !ok {
		return "", "", "", false
	}
	if area == projectroot.VirtualOutputLabel {
		return area, rel, tc.Host.SessionOutputDir, true
	}
	return area, rel, tc.Host.SessionScratchDir, true
}
