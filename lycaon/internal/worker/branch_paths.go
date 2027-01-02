package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fssync"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/pkg/api"
)

// PromoteRoots binds a worker task to primary/branch filesystem locations for merge.
type PromoteRoots struct {
	Roots        []projectroot.RootRef
	BranchRoot   string
	ActiveRootID string
}

// PromoteRootsForTask resolves promote path mapping for a worker overlay job.
func PromoteRootsForTask(task *api.WorkerTask, roots []projectroot.RootRef) PromoteRoots {
	if task == nil {
		return PromoteRoots{}
	}
	branch := task.WorkspaceRoot
	return PromoteRoots{
		Roots:        append([]projectroot.RootRef(nil), roots...),
		BranchRoot:   branch,
		ActiveRootID: task.WorkspaceRootID,
	}
}

// PromoteResult binds the chosen publication to its project locations.
type PromoteResult struct {
	PromoteRoots
	*session.WorkerResult
	task *api.WorkerTask
}

func OpenPromoteResult(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef) (*PromoteResult, error) {
	result, err := session.OpenWorkerResult(ctx, task, roots, "")
	if err != nil {
		return nil, err
	}
	return &PromoteResult{PromoteRoots: PromoteRootsForTask(task, roots), WorkerResult: result, task: task}, nil
}

// ReadPair reads the primary and the branch file of a qualified promote path.
func (p *PromoteResult) ReadPair(ctx context.Context, qualifiedPath string) (primary, branch checkpoint.Content, branchPresent bool, err error) {
	qualifiedPath = filepath.ToSlash(qualifiedPath)
	if qualifiedPath == "" {
		return primary, branch, false, nil
	}
	id, err := p.locateIdentity(p.task, qualifiedPath)
	if err != nil {
		return primary, branch, false, err
	}
	return p.ReadPairAt(ctx, id.RootID, id.ScopeRel)
}

// ReadPairAt reads the primary and the branch file of a structured root identity without re-resolving display strings.
func (p *PromoteResult) ReadPairAt(ctx context.Context, rootID, scopeRel string) (primary, branch checkpoint.Content, branchPresent bool, err error) {
	id, err := p.identityAt(p.task, rootID, scopeRel)
	if err != nil {
		return primary, branch, false, err
	}
	project, err := p.observeProject(p.task, id)
	if err != nil {
		return primary, branch, false, err
	}
	if !p.Live() {
		content, present, err := p.PublishedContent(ctx, id.RootID, id.ScopeRel)
		return project.content, content, present, err
	}
	snapshot, err := observePromoteFile(p.BranchRoot, id.Branch)
	return project.content, snapshot.content, snapshot.exists, err
}

// promoteIdentity is the structured location of one promote path: the root it
// belongs to, its scope-relative path, and the absolute source and branch
// locations those resolve to.
type promoteIdentity struct {
	RootID   string
	ScopeRel string
	Root     projectroot.RootRef
	Primary  string
	Branch   string
}

// locateIdentity resolves a qualified promote path to its structured root
// identity and filesystem locations. Multi-root spellings follow the baseline
// grammar (bare rel paths are primary-relative, "@label/rel" addresses another
// attached root), so paths are parsed once instead of re-resolved against the
// task-active root.
func (p PromoteRoots) locateIdentity(task *api.WorkerTask, qualifiedPath string) (promoteIdentity, error) {
	if task == nil {
		return promoteIdentity{}, projectroot.ErrNoProjectRoots
	}
	if len(p.Roots) <= 1 {
		return p.identityAt(task, p.singleRootID(), qualifiedPath)
	}
	root, scopeRel, ok := projectroot.ParseBaselinePath(p.Roots, qualifiedPath)
	if !ok {
		return promoteIdentity{}, fmt.Errorf("promote path %q does not address an attached project root", qualifiedPath)
	}
	return p.identityAt(task, root.ID, scopeRel)
}

// identityAt maps a structured root identity to its source and branch locations.
func (p PromoteRoots) identityAt(task *api.WorkerTask, rootID, scopeRel string) (promoteIdentity, error) {
	if task == nil {
		return promoteIdentity{}, projectroot.ErrNoProjectRoots
	}
	scopeRel = filepath.ToSlash(filepath.Clean(scopeRel))
	if !filepath.IsLocal(scopeRel) || strings.ContainsRune(scopeRel, 0) {
		return promoteIdentity{}, fmt.Errorf("invalid root-relative promote path %q", scopeRel)
	}
	if len(p.Roots) == 1 && rootID != p.Roots[0].ID {
		return promoteIdentity{}, fmt.Errorf("unknown project root %q", rootID)
	}
	if len(p.Roots) <= 1 {
		rel := filepath.FromSlash(scopeRel)
		id := promoteIdentity{
			ScopeRel: scopeRel,
			Primary:  filepath.Join(task.WorkspacePath, rel),
			Branch:   filepath.Join(p.BranchRoot, rel),
		}
		if len(p.Roots) == 1 {
			id.RootID, id.Root = p.Roots[0].ID, p.Roots[0]
		}
		return id, nil
	}
	root, ok := projectroot.RootRefByID(p.Roots, rootID)
	if !ok {
		return promoteIdentity{}, fmt.Errorf("unknown project root %q", rootID)
	}
	branchAbs, err := branchAbsFor(p, root.ID, scopeRel)
	if err != nil {
		return promoteIdentity{}, err
	}
	return promoteIdentity{
		RootID:   root.ID,
		ScopeRel: scopeRel,
		Root:     root,
		Primary:  filepath.Join(root.Path, filepath.FromSlash(scopeRel)),
		Branch:   branchAbs,
	}, nil
}

func (p PromoteRoots) singleRootID() string {
	if len(p.Roots) == 1 {
		return p.Roots[0].ID
	}
	return ""
}

// branchAbsFor maps a structured identity to its isolated branch location.
func branchAbsFor(p PromoteRoots, rootID, scopeRel string) (string, error) {
	if len(p.Roots) <= 1 {
		return filepath.Join(p.BranchRoot, filepath.FromSlash(scopeRel)), nil
	}
	dir, err := projectroot.BranchDirForID(rootID)
	if err != nil {
		return "", err
	}
	return filepath.Join(p.BranchRoot, dir, filepath.FromSlash(scopeRel)), nil
}

func (p PromoteRoots) writePrimaryBytes(task *api.WorkerTask, qualifiedPath string, content []byte, restoreMode *os.FileMode, verify func(fseffect.Target) error) error {
	qualifiedPath = filepath.ToSlash(qualifiedPath)
	if qualifiedPath == "" || qualifiedPath == "." || sandbox.HasParentTraversal(qualifiedPath) {
		return nil
	}
	id, err := p.locateIdentity(task, qualifiedPath)
	if err != nil {
		return err
	}
	return p.writePrimaryBytesAt(task, id.RootID, id.ScopeRel, content, restoreMode, verify)
}

func (p PromoteRoots) writePrimaryBytesAt(task *api.WorkerTask, rootID, scopeRel string, content []byte, restoreMode *os.FileMode, verify func(fseffect.Target) error) error {
	scopeRel = filepath.ToSlash(filepath.Clean(scopeRel))
	if scopeRel == "" || scopeRel == "." || sandbox.HasParentTraversal(scopeRel) {
		return nil
	}
	id, err := p.identityAt(task, rootID, scopeRel)
	if err != nil {
		return err
	}
	primaryRoot, err := p.primaryRootAt(task, id)
	if err != nil {
		return err
	}
	parent, err := filepath.Rel(primaryRoot, filepath.Dir(id.Primary))
	if err != nil {
		return err
	}
	// Folders are made inside the project folder only; one that is gone stays gone.
	if _, err := fseffect.MkdirAll(fseffect.Location{Root: primaryRoot, Rel: parent}, 0o750); err != nil {
		return err
	}
	if err := syncPromoteDirectoryTree(primaryRoot, filepath.Dir(id.Primary)); err != nil {
		return err
	}
	mode := os.FileMode(0o600)
	if restoreMode != nil {
		mode = restoreMode.Perm()
	}
	// The rooted location rejects symlinked parent components.
	primaryRel, err := filepath.Rel(primaryRoot, id.Primary)
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location:     fseffect.Location{Root: primaryRoot, Rel: primaryRel},
		Source:       bytes.NewReader(content),
		Mode:         mode,
		PreserveMode: restoreMode == nil,
		DirMode:      0o750,
		BeforeCommit: func(target fseffect.Target, _ fseffect.Result) error {
			if verify != nil {
				return verify(target)
			}
			return nil
		},
	})
	return err
}

// primaryRootAt returns the source root directory that contains the identity.
func (p PromoteRoots) primaryRootAt(task *api.WorkerTask, id promoteIdentity) (string, error) {
	if task == nil {
		return "", projectroot.ErrNoProjectRoots
	}
	if len(p.Roots) <= 1 {
		return filepath.Abs(task.WorkspacePath)
	}
	if id.RootID == "" {
		return "", projectroot.ErrNoProjectRoots
	}
	return filepath.Abs(id.Root.Path)
}

func syncPromoteDirectoryTree(root, leaf string) error {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	current, err := filepath.Abs(leaf)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(rootAbs, current)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return projectroot.ErrPathEscape
	}
	for {
		dir, openErr := os.Open(current)
		if openErr != nil {
			return openErr
		}
		syncErr := fssync.File(dir)
		closeErr := dir.Close()
		if syncErr != nil {
			return syncErr
		}
		if closeErr != nil {
			return closeErr
		}
		if current == rootAbs {
			return nil
		}
		current = filepath.Dir(current)
	}
}

func (p PromoteRoots) dropPrimary(task *api.WorkerTask, qualifiedPath string, verify func(fseffect.Target) error) error {
	qualifiedPath = filepath.ToSlash(qualifiedPath)
	if qualifiedPath == "" || qualifiedPath == "." || sandbox.HasParentTraversal(qualifiedPath) {
		return nil
	}
	id, err := p.locateIdentity(task, qualifiedPath)
	if err != nil {
		return err
	}
	return p.dropPrimaryAt(task, id.RootID, id.ScopeRel, verify)
}

// dropPrimaryAt removes the structured source-root location.
func (p PromoteRoots) dropPrimaryAt(task *api.WorkerTask, rootID, scopeRel string, verify func(fseffect.Target) error) error {
	scopeRel = filepath.ToSlash(filepath.Clean(scopeRel))
	if scopeRel == "" || scopeRel == "." || sandbox.HasParentTraversal(scopeRel) {
		return nil
	}
	id, err := p.identityAt(task, rootID, scopeRel)
	if err != nil {
		return err
	}
	primaryRoot, err := p.primaryRootAt(task, id)
	if err != nil {
		return err
	}
	primaryRel, err := filepath.Rel(primaryRoot, id.Primary)
	if err != nil {
		return err
	}
	_, err = fseffect.Remove(fseffect.RemoveRequest{Kind: fseffect.RemoveFile,
		Location:     fseffect.Location{Root: primaryRoot, Rel: primaryRel},
		BeforeCommit: verify,
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
