package settings

import (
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
		if !g.currentActionCoversTarget(action, target) && !grantedPathCoversTarget(g, cfg.Grants, action, target) {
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
		path, pathWrite := strings.TrimSpace(operand.Path), operand.Write
		// Worker-branch paths are an OAR reject.
		if path == "" || enginepaths.IsWorkerBranchPath(path) {
			continue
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
		if target.OutsideRoots {
			// The card names the resolved spelling and, for reads, whether the
			// target exists; both come from the host's own resolution and probe.
			if len(action.Invocation.ResolvedFiles) == len(declared) {
				target.ResolvedPath = strings.TrimSpace(action.Invocation.ResolvedFiles[i])
			}
			if link != "" {
				target.ResolvedPath = link
			}
			if mode == gate.ModeRead {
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
		if mode == gate.ModeWrite && protectedpath.IsCredentialFile(path) {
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
	if len(action.Invocation.NativePathTargets) == 0 {
		return action
	}
	inv := action.Invocation
	targets := make([]hitl.NativePathTarget, 0, len(inv.NativePathTargets))
	files := make([]string, 0, len(inv.NativePathTargets))
	resolved := make([]string, 0, len(inv.ResolvedFiles))
	for i, target := range inv.NativePathTargets {
		if !target.Write && exactControlPlaneRead(ctx, target.Path) {
			continue
		}
		targets = append(targets, target)
		files = append(files, target.Path)
		if len(inv.ResolvedFiles) == len(inv.NativePathTargets) {
			resolved = append(resolved, inv.ResolvedFiles[i])
		}
	}
	if len(targets) != len(inv.NativePathTargets) {
		inv.NativePathTargets, inv.Files, inv.ResolvedFiles = targets, files, resolved
		action.Invocation = inv
	}
	return action
}
