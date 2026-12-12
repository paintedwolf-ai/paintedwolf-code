package privategit

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

type sourceRepoLayout struct {
	worktreeDir   string
	gitDir        string
	commonDir     string
	objectDirs    []string
	isLinkedWT    bool
	worktreeName  string
	submoduleRels []string
}

func resolveSourceRepoLayout(
	rootTrunkPath string,
	repoRel string,
	authorizedDirs []string,
	forbiddenDirs []string,
) (sourceRepoLayout, error) {
	canonicalRoot := canonicalCleanPath(rootTrunkPath)
	if canonicalRoot == "" {
		return sourceRepoLayout{}, ErrUnauthorizedGitTarget
	}
	worktreeDir := canonicalRoot
	if repoRel != "." && repoRel != "" {
		cleanRel := cleanSlashRel(repoRel)
		if cleanRel == ".." || strings.HasPrefix(cleanRel, "../") {
			return sourceRepoLayout{}, ErrUnauthorizedGitTarget
		}
		worktreeDir = filepath.Join(canonicalRoot, filepath.FromSlash(cleanRel))
	}
	wtRoot, err := os.OpenRoot(worktreeDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return sourceRepoLayout{}, ErrNoSourceRepository
		}
		return sourceRepoLayout{}, err
	}
	defer func() { _ = wtRoot.Close() }()

	dotGit := filepath.Join(worktreeDir, ".git")
	linfo, err := wtRoot.Lstat(".git")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return sourceRepoLayout{}, ErrNoSourceRepository
		}
		return sourceRepoLayout{}, mapRootAccessError(err)
	}
	if linfo.Mode()&fs.ModeSymlink != 0 {
		return sourceRepoLayout{}, ErrUnauthorizedGitTarget
	}

	allowed := make([]string, 0, len(authorizedDirs)+1)
	allowed = append(allowed, canonicalRoot)
	for _, a := range authorizedDirs {
		if a == rootTrunkPath || a == canonicalRoot {
			continue
		}
		if c := canonicalCleanPath(a); c != "" {
			allowed = append(allowed, c)
		}
	}

	var gitDir, commonDir string
	var isLinkedWT bool
	var wtName string

	if linfo.IsDir() {
		if repoRel == "." || repoRel == "" {
			gitDir = dotGit
		} else {
			gitDir = canonicalCleanPath(dotGit)
		}
		commonDir = gitDir
	} else if linfo.Mode().IsRegular() {
		raw, _, rErr := readBoundedRegularFromRoot(wtRoot, ".git", maxGitPointerBytes)
		if rErr != nil {
			return sourceRepoLayout{}, rErr
		}
		target, ok := parseGitdirPointer(worktreeDir, string(raw))
		if !ok {
			return sourceRepoLayout{}, ErrUnauthorizedGitTarget
		}
		gitDir = canonicalCleanPath(target)
		if gitDir == "" || isUnderAny(gitDir, forbiddenDirs) {
			return sourceRepoLayout{}, ErrUnauthorizedGitTarget
		}
		resolvedCommon, hasCommon, cErr := resolveCommonDirFile(gitDir)
		if cErr != nil {
			return sourceRepoLayout{}, cErr
		}
		commonDir = resolvedCommon
		if isUnderAny(commonDir, forbiddenDirs) {
			return sourceRepoLayout{}, ErrUnauthorizedGitTarget
		}
		if hasCommon {
			isLinkedWT = true
			wtName = filepath.Base(gitDir)
		}
		if !isAuthorizedGitDir(dotGit, gitDir, commonDir, allowed) {
			return sourceRepoLayout{}, ErrUnauthorizedGitTarget
		}
	} else {
		return sourceRepoLayout{}, ErrUnauthorizedGitTarget
	}

	var objDirs []string
	var objErr error
	var subRels []string
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		objDirs, objErr = collectAuthorizedObjectDirs(commonDir, gitDir, allowed, forbiddenDirs)
	}()
	go func() {
		defer wg.Done()
		subRels = parseSubmodulePaths(filepath.Join(worktreeDir, ".gitmodules"))
	}()
	wg.Wait()
	if objErr != nil {
		return sourceRepoLayout{}, objErr
	}
	return sourceRepoLayout{
		worktreeDir:   worktreeDir,
		gitDir:        gitDir,
		commonDir:     commonDir,
		objectDirs:    objDirs,
		isLinkedWT:    isLinkedWT,
		worktreeName:  wtName,
		submoduleRels: subRels,
	}, nil
}

func parseGitdirPointer(baseDir, content string) (string, bool) {
	line := strings.TrimSpace(content)
	if !strings.HasPrefix(line, "gitdir:") {
		return "", false
	}
	val := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
	if val == "" || strings.ContainsRune(val, 0) {
		return "", false
	}
	if !filepath.IsAbs(val) {
		val = filepath.Join(baseDir, val)
	}
	return filepath.Clean(val), true
}

func resolveCommonDirFile(gitDir string) (string, bool, error) {
	raw, _, err := readBoundedRegularFromDir(gitDir, "commondir", maxGitPointerBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return gitDir, false, nil
	}
	if err != nil {
		return "", false, err
	}
	val := strings.TrimSpace(string(raw))
	if val == "" {
		return "", false, ErrUnauthorizedGitTarget
	}
	if !filepath.IsAbs(val) {
		val = filepath.Join(gitDir, val)
	}
	return canonicalCleanPath(val), true, nil
}

func isAuthorizedGitDir(dotGit, gitDir, commonDir string, allowed []string) bool {
	if isUnderAny(gitDir, allowed) && isUnderAny(commonDir, allowed) {
		return true
	}
	proven, err := ProveLinkedWorktree(dotGit, gitDir)
	return err == nil && proven == commonDir
}

// ProveLinkedWorktree returns the common Git directory of the linked worktree whose .git file is
// dotGit and whose administrative directory is gitDir. A gitlink alone claims nothing: the proof is
// Git's own storage layout pointing back. gitDir must record dotGit as its worktree, name a common
// directory through its commondir file, and sit in that directory's worktrees/ folder.
func ProveLinkedWorktree(dotGit, gitDir string) (string, error) {
	gitDir = canonicalCleanPath(gitDir)
	backRaw, err := readRegularGitFile(filepath.Join(gitDir, "gitdir"))
	if err != nil {
		return "", err
	}
	backTarget := strings.TrimSpace(backRaw)
	if !filepath.IsAbs(backTarget) {
		backTarget = filepath.Join(gitDir, backTarget)
	}
	if backTarget == "" || canonicalCleanPath(backTarget) != canonicalCleanPath(dotGit) {
		return "", ErrUnauthorizedGitTarget
	}
	commonDir, hasCommon, err := resolveCommonDirFile(gitDir)
	if err != nil {
		return "", err
	}
	if !hasCommon || filepath.Dir(gitDir) != filepath.Join(commonDir, "worktrees") {
		return "", ErrUnauthorizedGitTarget
	}
	commonRoot, err := os.OpenRoot(commonDir)
	if err != nil {
		return "", ErrUnauthorizedGitTarget
	}
	defer func() { _ = commonRoot.Close() }()
	for _, required := range []string{"HEAD", "config", "objects"} {
		info, err := commonRoot.Lstat(required)
		if err != nil || info.Mode()&fs.ModeSymlink != 0 {
			return "", ErrUnauthorizedGitTarget
		}
	}
	return commonDir, nil
}

func readRegularGitFile(path string) (string, error) {
	raw, _, err := readBoundedRegularFromDir(filepath.Dir(path), filepath.Base(path), maxGitPointerBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", ErrUnauthorizedGitTarget
		}
		return "", err
	}
	return string(raw), nil
}

func collectAuthorizedObjectDirs(commonDir, gitDir string, allowed, forbidden []string) ([]string, error) {
	commonRoot, err := os.OpenRoot(commonDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = commonRoot.Close() }()

	if objInfo, oErr := commonRoot.Lstat("objects"); oErr == nil {
		if objInfo.Mode()&fs.ModeSymlink != 0 || !objInfo.IsDir() {
			return nil, ErrUnauthorizedGitTarget
		}
	} else if !errors.Is(oErr, fs.ErrNotExist) {
		return nil, mapRootAccessError(oErr)
	}

	primaryObj := filepath.Join(commonDir, "objects")
	dirs := []string{primaryObj}
	if gitDir != commonDir {
		gitRoot, gErr := os.OpenRoot(gitDir)
		if gErr != nil {
			return nil, gErr
		}
		wtInfo, wErr := gitRoot.Lstat("objects")
		_ = gitRoot.Close()
		if wErr == nil {
			if wtInfo.Mode()&fs.ModeSymlink != 0 {
				return nil, ErrUnauthorizedGitTarget
			}
			if wtInfo.IsDir() {
				dirs = append(dirs, filepath.Join(gitDir, "objects"))
			}
		} else if !errors.Is(wErr, fs.ErrNotExist) {
			return nil, mapRootAccessError(wErr)
		}
	}
	raw, _, err := readBoundedRegularFromRoot(commonRoot, filepath.Join("objects", "info", "alternates"), maxGitMetadataBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return dirs, nil
		}
		return nil, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		target := line
		if !filepath.IsAbs(target) {
			target = filepath.Join(primaryObj, target)
		}
		cleanTarget := canonicalCleanPath(target)
		if cleanTarget == "" || isUnderAny(cleanTarget, forbidden) || !isUnderAny(cleanTarget, allowed) {
			return nil, ErrUnauthorizedGitTarget
		}
		dirs = append(dirs, cleanTarget)
	}
	return dirs, nil
}

func parseSubmodulePaths(gitmodulesPath string) []string {
	raw, _, err := readBoundedRegularFromDir(filepath.Dir(gitmodulesPath), filepath.Base(gitmodulesPath), maxGitMetadataBytes)
	if err != nil {
		return nil
	}
	var paths []string
	for _, line := range strings.Split(string(raw), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "path") {
			continue
		}
		rel := filepath.ToSlash(filepath.Clean(strings.TrimSpace(v)))
		if rel != "" && rel != "." && !strings.HasPrefix(rel, "..") && !strings.HasPrefix(rel, "/") {
			paths = append(paths, rel)
		}
	}
	sort.Strings(paths)
	return paths
}

func canonicalCleanPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return ""
	}
	if resolved, rErr := filepath.EvalSymlinks(abs); rErr == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(abs)
}

func isUnderAny(target string, roots []string) bool {
	target = canonicalCleanPath(target)
	if target == "" {
		return false
	}
	for _, r := range roots {
		rc := canonicalCleanPath(r)
		if rc == "" {
			continue
		}
		if target == rc || strings.HasPrefix(target, rc+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
