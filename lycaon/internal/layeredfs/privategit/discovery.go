package privategit

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/gitrepo"
)

type authorizedObjectDir struct {
	path string
	info fs.FileInfo
}

// BorrowedObjectsError refuses a repository that borrows objects from Folder, which is in none of the
// project's folders.
type BorrowedObjectsError struct{ Folder string }

func (e *BorrowedObjectsError) Error() string {
	return ErrUnauthorizedGitTarget.Error() + ": objects borrowed from " + e.Folder
}

func (e *BorrowedObjectsError) Unwrap() error { return ErrUnauthorizedGitTarget }

type sourceRepoLayout struct {
	worktreeDir       string
	gitDir            string
	commonDir         string
	objectDirs        []string
	authorizedObjects []authorizedObjectDir
	isLinkedWT        bool
	worktreeName      string
	submoduleRels     []string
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
		return sourceRepoLayout{}, rootAccessError(wtRoot, ".git", false, err, ErrUnauthorizedGitTarget)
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
		raw, _, rErr := readBoundedRegularFromRoot(wtRoot, ".git", gitrepo.MaxRefBytes)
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

	var objDirs []authorizedObjectDir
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
	objPaths := make([]string, 0, len(objDirs))
	for _, d := range objDirs {
		objPaths = append(objPaths, d.path)
	}
	return sourceRepoLayout{
		worktreeDir:       worktreeDir,
		gitDir:            gitDir,
		commonDir:         commonDir,
		objectDirs:        objPaths,
		authorizedObjects: objDirs,
		isLinkedWT:        isLinkedWT,
		worktreeName:      wtName,
		submoduleRels:     subRels,
	}, nil
}

// SourceObjectDirs names the folders holding the objects of the project's repository at repoRel below
// projectDir. granted are the project's folders.
func (m *Manager) SourceObjectDirs(viewID, projectDir, repoRel string, granted []string) ([]string, error) {
	layout, err := resolveSourceRepoLayout(projectDir, repoRel, granted, forbiddenTargetDirs(m, viewID))
	return layout.objectDirs, err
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
	raw, err := readBoundedRegularFromDir(gitDir, "commondir", gitrepo.MaxRefBytes)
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
	raw, err := readBoundedRegularFromDir(filepath.Dir(path), filepath.Base(path), gitrepo.MaxRefBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", ErrUnauthorizedGitTarget
		}
		return "", err
	}
	return string(raw), nil
}

func statVerifiedSubdirInRoot(root *os.Root, rel string) (fs.FileInfo, bool, error) {
	dir, err := openFolderIn(root, rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, rootAccessError(root, rel, true, err, ErrUnauthorizedGitTarget)
	}
	openedInfo, err := dir.Stat(".")
	_ = dir.Close()
	if err != nil {
		return nil, false, err
	}
	return openedInfo, true, nil
}

func statVerifiedObjectDir(path string) (fs.FileInfo, bool, error) {
	linfo, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if linfo.Mode()&fs.ModeSymlink != 0 || !linfo.IsDir() {
		return nil, false, ErrUnauthorizedGitTarget
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, false, err
	}
	dot, oErr := root.Open(".")
	if oErr != nil {
		_ = root.Close()
		return nil, false, oErr
	}
	openedInfo, stErr := dot.Stat()
	_ = dot.Close()
	_ = root.Close()
	if stErr != nil {
		return nil, false, stErr
	}
	if !openedInfo.IsDir() || !os.SameFile(linfo, openedInfo) {
		return nil, false, ErrUnauthorizedGitTarget
	}
	return openedInfo, true, nil
}

func collectAuthorizedObjectDirs(commonDir, gitDir string, allowed, forbidden []string) ([]authorizedObjectDir, error) {
	commonRoot, err := os.OpenRoot(commonDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = commonRoot.Close() }()

	primaryInfo, primaryExists, oErr := statVerifiedSubdirInRoot(commonRoot, "objects")
	if oErr != nil {
		return nil, oErr
	}

	primaryObj := filepath.Join(commonDir, "objects")
	var dirs []authorizedObjectDir
	if primaryExists && primaryInfo != nil {
		dirs = append(dirs, authorizedObjectDir{path: primaryObj, info: primaryInfo})
	}
	if gitDir != commonDir {
		gitRoot, gErr := os.OpenRoot(gitDir)
		if gErr != nil {
			return nil, gErr
		}
		wtInfo, wtExists, wErr := statVerifiedSubdirInRoot(gitRoot, "objects")
		_ = gitRoot.Close()
		if wErr != nil {
			return nil, wErr
		}
		if wtExists && wtInfo != nil {
			dirs = append(dirs, authorizedObjectDir{path: filepath.Join(gitDir, "objects"), info: wtInfo})
		}
	}
	if !primaryExists {
		return dirs, nil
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
		if cleanTarget == "" || isUnderAny(cleanTarget, forbidden) {
			return nil, ErrUnauthorizedGitTarget
		}
		if !isUnderAny(cleanTarget, allowed) {
			return nil, &BorrowedObjectsError{Folder: cleanTarget}
		}
		altInfo, altExists, aErr := statVerifiedObjectDir(cleanTarget)
		if aErr != nil {
			return nil, aErr
		}
		if altExists && altInfo != nil {
			dirs = append(dirs, authorizedObjectDir{path: cleanTarget, info: altInfo})
		}
	}
	return dirs, nil
}

func parseSubmodulePaths(gitmodulesPath string) []string {
	raw, err := readBoundedRegularFromDir(filepath.Dir(gitmodulesPath), filepath.Base(gitmodulesPath), maxGitMetadataBytes)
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
