package adapter

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
)

func gitSeedError(rel string, err error) error {
	var classified *AdapterError
	var overrun *BudgetOverrunError
	var capacity *WorkspaceCapacityError
	if errors.As(err, &classified) || errors.As(err, &overrun) || errors.As(err, &capacity) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return &AdapterError{
		AdapterID: AdapterEagerCopy, Op: "seed_git", ReasonCode: ReasonGitSeedFailed,
		Diagnostic: rel + ": " + err.Error(), Cause: err,
	}
}

var sharedRootGitStores sync.Map // map[string]*privategit.RetainedObjectStore

type gitStoreRegistry struct {
	mu     sync.Mutex
	byRoot map[string]*privategit.RetainedObjectStore
}

func newGitStoreRegistry() *gitStoreRegistry {
	return &gitStoreRegistry{byRoot: make(map[string]*privategit.RetainedObjectStore)}
}

func (r *gitStoreRegistry) storeForPrepare(runtimeDir string, grants []RootGrant) (*privategit.RetainedObjectStore, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	folder := runtimeDir
	for _, g := range grants {
		if g.IsPrimary {
			folder = g.SourcePath
			break
		}
	}
	key, err := privategit.ResolveProjectPath(folder)
	if err != nil {
		return nil, err
	}
	if s, ok := r.byRoot[key]; ok && storeDirExists(s) {
		return s, nil
	}
	if v, ok := sharedRootGitStores.Load(key); ok {
		if s, ok := v.(*privategit.RetainedObjectStore); ok && storeDirExists(s) {
			r.byRoot[key] = s
			return s, nil
		}
	}
	storeDir := retainedGitStoreDir(runtimeDir)
	s, err := privategit.NewRetainedObjectStore(storeDir)
	if err != nil {
		return nil, err
	}
	r.byRoot[key] = s
	sharedRootGitStores.Store(key, s)
	return s, nil
}

func storeDirExists(s *privategit.RetainedObjectStore) bool {
	if s == nil || s.RootDir() == "" {
		return false
	}
	st, err := os.Stat(s.ObjectsDir())
	return err == nil && st.IsDir()
}

func outcomeStore(out *seedOutcome) *privategit.RetainedObjectStore {
	if out == nil {
		return nil
	}
	return out.gitStore
}

func outcomeLeases(out *seedOutcome) []string {
	if out == nil {
		return nil
	}
	return out.gitLeases
}

func releaseGitLeases(store *privategit.RetainedObjectStore, leases []string) {
	if store == nil {
		return
	}
	for _, lid := range leases {
		if lid != "" {
			_ = store.ReleaseLease(lid)
		}
	}
}

func cleanupFailedPrepare(req PrepareRequest, runtimeViewDir, pristineDir, manifestPath string, out *seedOutcome, core *layeredfs.Core) {
	releaseGitLeases(outcomeStore(out), outcomeLeases(out))
	if core != nil {
		_ = core.ReleaseView()
	}
	_ = RemoveAllForceWritable(runtimeViewDir)
	_ = RemoveAllForceWritable(pristineDir)
	_ = os.Remove(manifestPath)
	if req.BackingDir != "" {
		_ = RemoveAllForceWritable(req.BackingDir)
	}
	for _, dir := range req.TargetRootDirs {
		if strings.TrimSpace(dir) != "" {
			_ = RemoveAllForceWritable(dir)
		}
	}
}

type seededGitInterceptor struct {
	redirects map[layeredfs.QualifiedPath]layeredfs.QualifiedPath
}

func (g *seededGitInterceptor) InterceptGitAccess(viewID string, qpath layeredfs.QualifiedPath, writeIntent bool) (layeredfs.GitInterceptOutcome, error) {
	if qpath.RootID == "__privategit__" {
		return layeredfs.GitInterceptOutcome{Intercepted: true}, nil
	}
	rel := filepath.ToSlash(filepath.Clean(qpath.Rel))
	for gitPath, privTarget := range g.redirects {
		if qpath.RootID != gitPath.RootID {
			continue
		}
		if rel == gitPath.Rel {
			return layeredfs.GitInterceptOutcome{
				Intercepted:  true,
				RedirectRoot: privTarget.RootID,
				RedirectRel:  privTarget.Rel,
			}, nil
		}
		prefix := gitPath.Rel + "/"
		if strings.HasPrefix(rel, prefix) {
			sub := strings.TrimPrefix(rel, prefix)
			return layeredfs.GitInterceptOutcome{
				Intercepted:  true,
				RedirectRoot: privTarget.RootID,
				RedirectRel:  filepath.ToSlash(filepath.Join(privTarget.Rel, sub)),
			}, nil
		}
	}
	return layeredfs.GitInterceptOutcome{}, nil
}

func defaultSeedGitInitializer(ctx context.Context, spec SeedGitRepoSpec) (SeedGitInitResult, error) {
	if err := ctx.Err(); err != nil {
		return SeedGitInitResult{}, &AdapterError{AdapterID: AdapterEagerCopy, Op: "seed_git", ReasonCode: ReasonContextCanceled, Diagnostic: err.Error(), Cause: err}
	}
	source, err := resolveAndValidateGitSpec(spec)
	if err != nil {
		return SeedGitInitResult{}, err
	}
	defer source.close()
	entries, bytesCount, err := source.survey(ctx, spec.MaxEntries, spec.MaxBytes)
	if err != nil {
		return SeedGitInitResult{AddedEntries: entries, AddedBytes: bytesCount}, err
	}

	parentDir := filepath.Dir(spec.PrivateGitDir)
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return SeedGitInitResult{}, err
	}
	stageDir, err := os.MkdirTemp(parentDir, ".git-stage-*")
	if err != nil {
		return SeedGitInitResult{}, err
	}
	cleanupStage := func() { _ = os.RemoveAll(stageDir) }

	headRef, err := source.populate(ctx, stageDir)
	if err != nil {
		cleanupStage()
		return SeedGitInitResult{}, err
	}

	store := spec.RetainedStore
	if store == nil {
		store, err = privategit.NewRetainedObjectStoreContext(ctx, filepath.Join(parentDir, ".retained-store"))
		if err != nil {
			cleanupStage()
			return SeedGitInitResult{}, err
		}
	}
	metrics, reachable, err := store.ImportRepositoryObjects(ctx, source.objectDirs, nil)
	if err != nil {
		cleanupStage()
		return SeedGitInitResult{}, err
	}
	holder := spec.ViewID + ":" + spec.RootID + ":" + spec.RepoRelPath
	leaseID, err := store.RetainForView(holder, reachable)
	if err != nil {
		cleanupStage()
		return SeedGitInitResult{}, err
	}
	altPath := filepath.Join(stageDir, "objects", "info", "alternates")
	if err := os.WriteFile(altPath, []byte(store.ObjectsDir()+"\n"), 0o600); err != nil {
		_ = store.ReleaseLease(leaseID)
		cleanupStage()
		return SeedGitInitResult{}, err
	}
	_ = os.RemoveAll(spec.PrivateGitDir)
	if err := os.Rename(stageDir, spec.PrivateGitDir); err != nil {
		_ = store.ReleaseLease(leaseID)
		cleanupStage()
		return SeedGitInitResult{}, err
	}
	return SeedGitInitResult{
		PrivateMetaDir: spec.PrivateGitDir,
		HeadRef:        headRef,
		ObjectCount:    metrics.ObjectsImported + metrics.ObjectsReused,
		ObjectsReused:  metrics.ObjectsReused,
		BytesImported:  metrics.BytesImported,
		BytesReused:    metrics.BytesReused,
		AddedEntries:   entries,
		AddedBytes:     bytesCount,
		LeaseID:        leaseID,
	}, nil
}

func resolveAndValidateGitSpec(spec SeedGitRepoSpec) (*seedGitSource, error) {
	worktreeDir := filepath.Dir(spec.SourceGitPath)
	grants := spec.AuthorizedGitDirs
	if len(grants) == 0 {
		grants = []string{worktreeDir}
	}
	allowed := make([]string, 0, len(grants))
	for _, grant := range grants {
		resolved, err := privategit.ResolveProjectPath(grant)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		allowed = append(allowed, resolved)
	}

	target := spec.SourceGitPath
	if spec.IsGitlink {
		var err error
		target, err = privategit.ParseGitdirPointer(worktreeDir, spec.GitlinkContent)
		if err != nil {
			return nil, unauthorizedGitError("invalid gitlink syntax")
		}
	}
	git, err := privategit.OpenProjectGitFolder(target)
	if err != nil {
		return nil, err
	}
	source := &seedGitSource{git: git, common: git}
	if err := source.authorize(spec, allowed); err != nil {
		source.close()
		return nil, err
	}
	return source, nil
}

func (s *seedGitSource) authorize(spec SeedGitRepoSpec, allowed []string) error {
	gitDir := filepath.Clean(s.git.Name())
	var common *os.Root
	var err error
	if isPathUnderAllowed(gitDir, allowed) {
		common, err = resolveValidatedCommonDir(s.git, allowed)
		if err != nil {
			return err
		}
	} else {
		if !spec.IsGitlink {
			return unauthorizedGitError("repository outside granted roots")
		}
		if err := requireWorktreeMarker(s.git); err != nil {
			return err
		}
		common, err = privategit.OpenLinkedCommon(spec.SourceGitPath, s.git)
		if err != nil {
			return unauthorizedGit(err)
		}
		allowed = append(allowed, gitDir, filepath.Clean(common.Name()))
	}
	s.common = common
	s.objectDirs, err = resolveValidatedObjectDirs(common, s.git, allowed)
	return err
}

func resolveValidatedCommonDir(git *os.Root, allowed []string) (*os.Root, error) {
	linfo, err := git.Lstat("commondir")
	if errors.Is(err, fs.ErrNotExist) {
		return git, nil
	}
	if err != nil {
		return nil, err
	}
	if !linfo.Mode().IsRegular() {
		return nil, unauthorizedGitError("invalid commondir")
	}
	raw, err := gitrepo.ReadFileIn(git, "commondir", gitrepo.MaxRefBytes)
	if err != nil {
		return nil, err
	}
	val, err := privategit.ResolveMarker(git.Name(), raw)
	if err != nil {
		return nil, unauthorizedGit(err)
	}
	if val == filepath.Clean(git.Name()) {
		return git, nil
	}
	common, err := privategit.OpenProjectGitFolder(val)
	if err != nil {
		return nil, err
	}
	if !isPathUnderAllowed(filepath.Clean(common.Name()), allowed) {
		_ = common.Close()
		return nil, unauthorizedGitError("commondir escapes granted roots")
	}
	return common, nil
}
