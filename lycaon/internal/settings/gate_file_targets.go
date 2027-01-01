package settings

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/sensitivepath"
)

// declaredFileTarget returns the highest-risk uncovered crossing.
func (g *RuleApprovalGate) declaredFileTarget(cfg ApprovalConfig, action hitl.ProposedAction) *gate.FileTarget {
	targets := g.declaredFileTargets(action)
	if len(targets) == 0 {
		return nil
	}
	// Strict reviews the write itself, so scratch authority stands for reads only.
	if cfg.Posture.ReviewsConfinedWrites() {
		for _, target := range targets {
			if target.Mode == gate.ModeWrite {
				target.WithinConfinement = false
			}
		}
	}
	pool := make([]*gate.FileTarget, 0, len(targets))
	for _, target := range targets {
		if !g.pathAuthorityCoversTarget(cfg.Grants, action, target) {
			pool = append(pool, target)
		}
	}
	if len(pool) == 0 {
		pool = targets
	}
	worst := worstFileTarget(pool)
	if len(pool) == 1 {
		return worst
	}
	// Copy the target before adding the rest that needs an answer.
	batch := *worst
	for _, target := range pool {
		if target != worst {
			batch.Others = append(batch.Others, *target)
		}
	}
	return &batch
}

// worstFileTarget picks the highest-risk crossing among candidates.
func worstFileTarget(candidates []*gate.FileTarget) *gate.FileTarget {
	worst := candidates[0]
	worstRank := fileTargetSeverityRank(worst)
	for _, target := range candidates[1:] {
		if rank := fileTargetSeverityRank(target); rank > worstRank {
			worst, worstRank = target, rank
		}
	}
	return worst
}

// fileTargetSeverityRank orders crossings by disclosure severity.
func fileTargetSeverityRank(t *gate.FileTarget) int {
	rank := 0
	if t.OutsideRoots && !t.WithinConfinement {
		rank = 1
	}
	if t.Sensitive {
		rank = 2
	}
	if t.ProtectedSubject {
		rank = 3
	}
	return rank
}

// declaresFiles reports whether the action settles its files. A command without
// bound operands does not before it runs, where confinement answers for the
// process; its prepared stream writes reach review as file changes.
func declaresFiles(action hitl.ProposedAction) bool {
	return action.Invocation.NativePathTargets != nil || !IsCommandToolName(action.Invocation.Tool) ||
		len(action.Mutations.FileChanges) > 0
}

// declaredFileWrite reports whether the action writes its i-th file.
func declaredFileWrite(action hitl.ProposedAction, i int) bool {
	targets := action.FileTargets()
	return i >= 0 && i < len(targets) && targets[i].Write
}

// declaredFileTargets returns every declared path crossing.
func (g *RuleApprovalGate) declaredFileTargets(action hitl.ProposedAction) []*gate.FileTarget {
	if !declaresFiles(action) {
		return nil
	}
	var targets []*gate.FileTarget
	roots := workspaceRoots(action)
	declared := action.FileTargets()
	for i, operand := range declared {
		raw, pathWrite := operand.Path, operand.Write
		// Worker-branch paths are an OAR reject.
		if strings.TrimSpace(raw) == "" || enginepaths.IsWorkerBranchPath(raw) {
			continue
		}
		path := raw
		// The question about a file reached over a link that leaves the folders
		// names the file, as if the action had.
		if reached := leavesOverLink(action, roots, operand); reached != "" {
			path = reached
		}
		mode := gate.ModeRead
		catalogMode := sensitivepath.ModeRead
		if pathWrite {
			mode, catalogMode = gate.ModeWrite, sensitivepath.ModeWrite
		}
		target := &gate.FileTarget{
			Path: path, Mode: mode,
			OutsideRoots: PathEscapesRoots(roots, path),
		}
		// A change of a link itself is judged by where the link is.
		link := changedLink(action, i)
		if link != "" {
			target.OutsideRoots = !slices.ContainsFunc(roots, func(root string) bool {
				return confine.PathAtOrUnder(link, fspath.CanonicalPath(root))
			})
		}
		// The card names the resolved spelling where the written one leaves open
		// which file it means and, for reads outside the roots, whether the target
		// exists; both come from the host's own resolution and probe.
		if target.OutsideRoots || projectroot.IsFolderAddress(path) {
			if len(action.Invocation.ResolvedFiles) == len(declared) {
				if strings.TrimSpace(action.Invocation.ResolvedFiles[i]) != "" {
					target.ResolvedPath = action.Invocation.ResolvedFiles[i]
				}
			}
			if link != "" {
				target.ResolvedPath = link
			}
			if target.OutsideRoots && mode == gate.ModeRead {
				probe := target.ResolvedPath
				if probe == "" && filepath.IsAbs(path) {
					probe = path
				}
				if probe != "" {
					target.Exists = entryExists(pathgrant.Canonical(probe))
				}
			}
		}
		target.WithinConfinement = pathWithinFileAuthority(action, roots, path, pathWrite)
		// ClassifyResolved covers sensitive descendants and path aliases.
		classify := g.sources.Locations.ClassifyResolved
		if bound := action.Invocation.NativePathTargets; i < len(bound) && bound[i].NamesOnly && !isFolder(action.Scope.ProjectDir, path) {
			classify = g.sources.Locations.MatchName
		}
		if link != "" {
			classify = func(_ string, mode sensitivepath.Mode) (sensitivepath.Match, bool) {
				return g.sources.Locations.MatchEntry(link, mode)
			}
		}
		if m, ok := classify(path, catalogMode); ok && (filepath.IsAbs(path) || !m.SaysNothingOf(storedPath(action, declared, i))) {
			target.Sensitive = true
			target.CatalogID = m.ID
			target.CatalogTitle = m.Title
			target.ProtectedSubject = m.Protected
			target.OnlyHolds = m.Below
		}
		// Credential files ask on write inside roots too; overlays cannot remove the class.
		if mode == gate.ModeWrite && changesCredentials(action, declared, i, roots, link) {
			target.ProtectedSubject = true
		}
		// Protected writes and key material remain reviewable inside roots.
		subject := confine.ClassifyBlockedWrite(path)
		if link != "" {
			subject = confine.ClassifyBlockedEntry(link)
		}
		if subject.Kind == confine.WriteSubjectKeyMaterial ||
			(subject.Kind != confine.WriteSubjectOrdinary && mode == gate.ModeWrite) {
			target.ProtectedSubject, target.OnlyHolds = true, false
		}
		if target.OutsideRoots || target.ProtectedSubject {
			targets = append(targets, target)
		}
	}
	return targets
}

// changesCredentials reports a change of a credential file, by the name the
// action gives or by where that name leads inside a root, or the removal or move
// of a whole credential folder.
func changesCredentials(action hitl.ProposedAction, declared []hitl.NativePathTarget, i int, roots []string, link string) bool {
	place := cmp.Or(link, storedPath(action, declared, i))
	names := []string{declared[i].Path}
	for _, root := range roots {
		if rel, err := filepath.Rel(fspath.CanonicalPath(root), place); err == nil && filepath.IsLocal(rel) {
			names = append(names, rel)
		}
	}
	if slices.ContainsFunc(names, protectedpath.IsCredentialFile) {
		return true
	}
	change := declared[i].Change
	return (change == hitl.FileRemoval || change == hitl.FileMove) && link == "" &&
		isFolder(action.Scope.ProjectDir, declared[i].Path) && slices.ContainsFunc(names, protectedpath.IsCredentialFolder)
}

// leavesOverLink returns the file outside the attached folders that target
// reaches over a link inside them, else "". A worker with its own branch works
// only there, so no answer could open the file for it.
func leavesOverLink(action hitl.ProposedAction, roots []string, target hitl.NativePathTarget) string {
	path := strings.TrimSpace(target.Path)
	if _, _, session := projectroot.SessionAddress(path); session || slices.ContainsFunc(roots, enginepaths.IsWorkerBranchPath) {
		return ""
	}
	if !filepath.IsAbs(path) {
		abs, _, err := projectroot.ResolveAbs(action.Scope.Folders, "", path)
		if !projectroot.IsFolderAddress(path) || err != nil {
			abs = filepath.Join(action.Scope.ProjectDir, path)
		}
		path = abs
	}
	return pathgrant.LeadsOutside(path, roots, target.Write)
}

// changedLink is the physical path of the link that the i-th change removes,
// moves or replaces; empty when the change reaches no link or follows one.
func changedLink(action hitl.ProposedAction, i int) string {
	targets := action.Invocation.NativePathTargets
	if i >= len(targets) || !targets[i].Change.ChangesEntry() {
		return ""
	}
	path := strings.TrimSpace(targets[i].Path)
	if !filepath.IsAbs(path) {
		path = filepath.Join(action.Scope.ProjectDir, path)
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return ""
	}
	return fspath.EntryPath(path)
}

// storedPath follows links to the file an action reaches through declared[i].
func storedPath(action hitl.ProposedAction, declared []hitl.NativePathTarget, i int) string {
	path := strings.TrimSpace(declared[i].Path)
	if resolved := action.Invocation.ResolvedFiles; len(resolved) == len(declared) && strings.TrimSpace(resolved[i]) != "" {
		path = strings.TrimSpace(resolved[i])
	}
	if !filepath.IsAbs(path) && !strings.HasPrefix(path, "~") {
		path = filepath.Join(action.Scope.ProjectDir, path)
	}
	return pathgrant.Canonical(path)
}

// isFolder reports whether path, relative to root when it is not absolute, is a
// folder or leads to one.
func isFolder(root, path string) bool {
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// entryExists is nil when the host could not look.
func entryExists(path string) *bool {
	if path == "" {
		return nil
	}
	_, err := os.Lstat(path)
	if err != nil && !os.IsNotExist(err) {
		return nil
	}
	exists := err == nil
	return &exists
}

func pathWithinFileAuthority(action hitl.ProposedAction, roots []string, path string, write bool) bool {
	c := action.Execution.Contained
	if !write && confine.PathWithinRoots(path, c.ReadRoots) {
		return true
	}
	root, err := confine.NativeFilesystemRootForPath(roots, action.Scope.GrantedWriteRoots, action.Scope.SessionScratchRoot, path, write)
	return err == nil && root != ""
}

type exactControlPlaneReadsKey struct{}

// WithExactControlPlaneReads adds the host's exact reads to those ctx carries
// into rule evaluation. Explicit deny rules still see the full set of paths.
func WithExactControlPlaneReads(ctx context.Context, paths []string) context.Context {
	if len(paths) == 0 {
		return ctx
	}
	prior, _ := ctx.Value(exactControlPlaneReadsKey{}).([]string)
	return context.WithValue(ctx, exactControlPlaneReadsKey{}, append(slices.Clone(prior), paths...))
}

func exactControlPlaneRead(ctx context.Context, path string) bool {
	paths, _ := ctx.Value(exactControlPlaneReadsKey{}).([]string)
	return slices.Contains(paths, path)
}

func withoutReviewedControlPlaneReads(ctx context.Context, action hitl.ProposedAction) hitl.ProposedAction {
	reviewed := func(target hitl.NativePathTarget) bool {
		return !target.Write && exactControlPlaneRead(ctx, target.Path)
	}
	if !slices.ContainsFunc(action.Invocation.NativePathTargets, reviewed) {
		return action
	}
	return action.OnTargets(func(target hitl.NativePathTarget) bool { return !reviewed(target) })
}
