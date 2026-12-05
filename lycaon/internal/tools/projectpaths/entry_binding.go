package projectpaths

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// BindEntry binds a metadata operand and takes its no-follow snapshot before
// resolving the final link for admission.
func (p *ProgramPaths) BindEntry(ctx context.Context, operand string) (BoundPath, fseffect.EntryStat, error) {
	var observed BoundPath
	var snapshot fseffect.EntryStat
	var captured bool
	bound, err := p.bind(ctx, operand, false, func(addressed, modelPath string) {
		candidate, err := p.entryCandidate(ctx, addressed, modelPath)
		if err != nil || candidate.Resolved.Root.Path == "" {
			return
		}
		snapshot, err = candidate.Stat(false)
		observed, captured = candidate, err == nil
	}, true)
	if err != nil {
		return BoundPath{}, fseffect.EntryStat{}, err
	}
	if captured && observed.Resolved.Root == bound.Resolved.Root &&
		observed.rootIdentity == bound.rootIdentity && observed.exactRelative == bound.exactRelative &&
		observed.Resolved.ScopeRel == bound.Resolved.ScopeRel {
		if err := bound.Validate(); err != nil {
			return BoundPath{}, fseffect.EntryStat{}, err
		}
		return bound, snapshot, nil
	}
	stat, err := bound.Stat(false)
	return bound, stat, err
}

// entryCandidate uses only coordinates already placed beneath an admitted root.
// An operand that needs a grant or an alias must finish ordinary binding first.
func (p *ProgramPaths) entryCandidate(ctx context.Context, addressed, modelPath string) (BoundPath, error) {
	if branch := strings.TrimSpace(p.context.Source.WorkerBranchRoot); branch != "" {
		if filepath.IsAbs(modelPath) && !isLocalTo(branch, modelPath) {
			return BoundPath{}, nil
		}
		resolved, err := resolveUnderBranch(ctx, nil, p.context, branch, modelPath, sandbox.PathOpRead)
		if err != nil {
			return BoundPath{}, err
		}
		return p.bindResolved(ctx, resolved, addressed, false)
	}
	roots, active := p.context.Source.Roots, p.context.Source.ActiveRootID
	if root := p.cwd.Resolved.Root; p.cwd.Resolved.External && isLocalTo(root.Path, modelPath) {
		roots, active = []projectroot.RootRef{root}, root.ID
	}
	abs, root, err := projectroot.ResolveAbs(roots, active, modelPath)
	if err != nil {
		return BoundPath{}, err
	}
	return p.bindResolved(ctx, Resolved{
		Abs:         abs,
		Root:        root,
		ScopeRel:    projectroot.ScopeRel(root, abs),
		DisplayPath: projectroot.Qualify(roots, active, root, abs),
	}, addressed, false)
}

func isLocalTo(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(relative)
}
