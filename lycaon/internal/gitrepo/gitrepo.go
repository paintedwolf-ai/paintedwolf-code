// Package gitrepo discovers repository directories and linked worktree metadata from path facts.
// Discovery does not validate repository contents.
package gitrepo

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/fspath"
)

// ErrNotRepository reports that no repository holds a directory. Any other error
// of Discover means that it is not known.
var ErrNotRepository = errors.New("not a git repository")

// dotGit marks a repository top: a directory for an ordinary clone, a pointer file for a
// linked worktree or a submodule.
const dotGit = ".git"

// Repo locates a repository.
type Repo struct {
	// Root is the canonical work-tree top level.
	Root string
	// GitDir is this work tree's git directory: Root/.git for an ordinary clone, the
	// pointer target for a linked worktree or submodule.
	GitDir string
	// CommonDir holds refs, objects, and configuration shared by worktrees.
	CommonDir string
	// RegistryDir is the Git directory in which Git registers worktrees made from here.
	// Git calls it the common directory. It is not CommonDir where the storage is linked.
	RegistryDir string
}

// WorktreesDir holds one administrative directory for each registered worktree.
func (r Repo) WorktreesDir() string {
	return filepath.Join(r.RegistryDir, "worktrees")
}

// IsRoot reports whether dir holds a .git entry.
//
// Lstat, so a .git symlink counts by name; a dangling one still marks a boundary.
func IsRoot(dir string) bool {
	return checkRoot(dir) == nil
}

func checkRoot(dir string) error {
	_, err := os.Lstat(WorktreeEntry(dir))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return ErrNotRepository
	}
	return err
}

// WorktreeEntry names the .git directory or pointer for a worktree.
func WorktreeEntry(dir string) string {
	return filepath.Join(dir, dotGit)
}

// Discover returns the repository containing dir, walking up to the filesystem root.
// It answers ErrNotRepository when no ancestor holds a .git entry. With any other
// error the layout is not known, and Root is set if a .git entry was found.
func Discover(dir string) (Repo, error) {
	root, err := findRoot(dir)
	if err != nil {
		return Repo{}, err
	}
	return repoAt(root)
}

// MayHold reports whether dir is in a repository or could be in one.
func MayHold(dir string) bool {
	_, err := findRoot(dir)
	return !errors.Is(err, ErrNotRepository)
}

// findRoot finds the nearest .git entry without opening repository metadata.
func findRoot(dir string) (string, error) {
	cur := CanonicalDir(dir)
	for cur != "" {
		err := checkRoot(cur)
		if err == nil {
			return cur, nil
		}
		if !errors.Is(err, ErrNotRepository) {
			return "", fmt.Errorf("look for a repository: %w", err)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return "", ErrNotRepository
}

// LocalConfigFiles returns the files whose content decides what `git config --local`
// reports, or nil when the layout did not resolve and no verdict may be cached.
// config.worktree is listed even when extensions.worktreeConfig is off.
func (r Repo) LocalConfigFiles() []string {
	if r.GitDir == "" || r.CommonDir == "" {
		return nil
	}
	return []string{
		filepath.Join(r.CommonDir, "config"),
		filepath.Join(r.GitDir, "config.worktree"),
	}
}

// CanonicalDir returns dir absolute, symlink-resolved and cleaned, or "" when it cannot be
// made absolute. Absent trailing components resolve symlinks through their nearest ancestor.
func CanonicalDir(dir string) string {
	if strings.TrimSpace(dir) == "" {
		return ""
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	return fspath.CanonicalPath(abs)
}

// repoAt reads the layout for a directory already known to hold a .git entry. What
// that entry leads to may be missing or unreadable: the root stands, the rest does not.
func repoAt(root string) (Repo, error) {
	gitDir, err := gitDirAt(root)
	if err != nil {
		return Repo{Root: root}, fmt.Errorf("resolve the repository at %s: %w", root, err)
	}
	return layoutAt(root, gitDir)
}

func layoutAt(root, gitDir string) (Repo, error) {
	registryDir, err := readRegistryDir(gitDir)
	if err != nil {
		return Repo{Root: root}, fmt.Errorf("resolve the repository at %s: %w", root, err)
	}
	commonDir, err := SharedGitDir(registryDir)
	if err != nil {
		return Repo{Root: root}, fmt.Errorf("resolve the repository at %s: %w", root, err)
	}
	return Repo{Root: root, GitDir: gitDir, CommonDir: commonDir, RegistryDir: registryDir}, nil
}

// gitDirAt resolves the .git entry of root, a directory or a pointer to one.
func gitDirAt(root string) (string, error) {
	dot := WorktreeEntry(root)
	info, err := os.Stat(dot)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return dot, nil
	}
	gitDir, err := readGitDirPointer(root, dot)
	if err != nil {
		return "", err
	}
	// Without its directory, a missing commondir file would say nothing.
	return gitDir, requireDir(gitDir)
}

func requireDir(path string) error {
	info, err := os.Stat(path)
	if err == nil && !info.IsDir() {
		err = fmt.Errorf("%s is not a directory", path)
	}
	return err
}

// gitDirPrefix is the one line a .git pointer file carries.
const gitDirPrefix = "gitdir:"

// IsGitlinkFile reports whether path is a regular .git file whose first line starts with "gitdir:".
func IsGitlinkFile(path string) bool {
	return isGitlinkFile(path, os.Lstat, File(path).Read)
}

// IsGitlinkFileIn applies the same gitlink rule below an opened directory.
func IsGitlinkFileIn(root *os.Root, path string) bool {
	return isGitlinkFile(path, root.Lstat, func(limit int64) ([]byte, error) {
		return ReadFileIn(root, path, limit)
	})
}

func isGitlinkFile(path string, stat func(string) (os.FileInfo, error), read func(int64) ([]byte, error)) bool {
	if filepath.Base(path) != dotGit {
		return false
	}
	info, err := stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	line, err := readFirstLine(read(MaxRefBytes))
	return err == nil && strings.HasPrefix(line, gitDirPrefix)
}

func readFirstLine(raw []byte, err error) (string, error) {
	if err != nil {
		return "", err
	}
	line, _, _ := strings.Cut(string(raw), "\n")
	return strings.TrimSuffix(line, "\r"), nil
}

// ScopeIncludesLinkedCheckout reports whether any scoped path under projectDir
// is inside or contains a linked worktree or submodule (.git gitlink file).
func ScopeIncludesLinkedCheckout(projectDir string, paths []string) bool {
	projectDir = strings.TrimSpace(projectDir)
	if projectDir == "" {
		return false
	}
	root := CanonicalDir(projectDir)
	if root == "" {
		return false
	}
	if len(paths) == 0 {
		paths = []string{"."}
	}
	for _, raw := range paths {
		if scopePathIncludesLinkedCheckout(root, raw) {
			return true
		}
	}
	return false
}

func scopePathIncludesLinkedCheckout(root, raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	prefix := literalScopePrefix(trimmed)
	target := root
	if prefix != "." && prefix != "" {
		if filepath.IsAbs(prefix) {
			target = filepath.Clean(prefix)
		} else {
			target = filepath.Clean(filepath.Join(root, prefix))
		}
	}
	relative, err := filepath.Rel(root, target)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return false
	}
	for cur := target; ; {
		gitPath := WorktreeEntry(cur)
		if IsGitlinkFile(gitPath) {
			return true
		}
		if info, err := os.Lstat(gitPath); err == nil && info.IsDir() {
			break
		}
		if cur == root {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	info, err := os.Lstat(target)
	if err != nil || !info.IsDir() {
		return false
	}
	return dirContainsGitlink(target)
}

func literalScopePrefix(raw string) string {
	slash := filepath.ToSlash(strings.TrimSpace(raw))
	slash = strings.TrimPrefix(slash, "./")
	volume := filepath.VolumeName(raw)
	absolute := filepath.IsAbs(raw)
	slash = strings.TrimPrefix(slash, filepath.ToSlash(volume))
	if slash == "" || slash == "." {
		return "."
	}
	var kept []string
	for _, part := range strings.Split(slash, "/") {
		if part == "" || part == "." {
			continue
		}
		if strings.ContainsAny(part, "*?[") {
			break
		}
		kept = append(kept, part)
	}
	if len(kept) == 0 {
		if absolute {
			return volume + string(filepath.Separator)
		}
		return "."
	}
	prefix := filepath.Join(kept...)
	if absolute {
		return volume + string(filepath.Separator) + prefix
	}
	return prefix
}

func dirContainsGitlink(dir string) bool {
	const maxDirs = 512
	visited := 0
	found := false
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return fs.SkipDir
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			if d.Name() == dotGit && IsGitlinkFile(path) {
				found = true
				return fs.SkipAll
			}
			return nil
		}
		if d.Name() == dotGit {
			return fs.SkipDir
		}
		visited++
		if visited > maxDirs {
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// readGitDirPointer resolves a .git file to the git directory it names, relative to the
// work tree holding it.
func readGitDirPointer(root, dot string) (string, error) {
	line, err := readFirstLine(File(dot).Read(MaxRefBytes))
	if err != nil {
		return "", err
	}
	gitDir := GitDirFromPointer(root, line)
	if gitDir == "" {
		return "", fmt.Errorf("%s names no git directory", dot)
	}
	return gitDir, nil
}

// GitDirFromPointer resolves the first line of a gitfile against its worktree.
func GitDirFromPointer(root, contents string) string {
	line, _, _ := strings.Cut(contents, "\n")
	line = strings.TrimSuffix(line, "\r")
	path, ok := strings.CutPrefix(line, gitDirPrefix)
	if !ok {
		return ""
	}
	path = strings.TrimPrefix(path, " ")
	if strings.TrimSpace(path) == "" {
		return ""
	}
	return resolveAgainst(root, path)
}

// SharedGitDir returns the directory that holds the storage of a Git directory: the one
// it is linked to, or itself. An error means it could not be determined.
func SharedGitDir(gitDir string) (string, error) {
	shared, err := linkedCommonDir(gitDir)
	if err != nil {
		return "", err
	}
	if shared != "" {
		return shared, nil
	}
	return gitDir, nil
}

// readRegistryDir follows the commondir file of a linked worktree. No commondir file means
// an ordinary repository, where gitDir is its own registry dir. A commondir that exists and
// does not resolve is an error rather than gitDir.
func readRegistryDir(gitDir string) (string, error) {
	pointer := filepath.Join(gitDir, "commondir")
	line, err := readSingleLine(pointer)
	if errors.Is(err, fs.ErrNotExist) {
		return gitDir, nil
	}
	if err != nil {
		return "", fmt.Errorf("read the common directory from %s: %w", pointer, err)
	}
	registryDir := CommonDirFromPointer(gitDir, line)
	return registryDir, requireDir(registryDir)
}

// storageParts are the parts of a Git directory that git-new-workdir links to another one.
var storageParts = []string{"config", "info", "objects", "packed-refs", "refs"}

// PartsNotLinkedWith lists the parts of the storage of gitDir that do not link to the
// same directory as part does.
func PartsNotLinkedWith(gitDir, part string) []string {
	if !slices.Contains(storageParts, part) {
		return nil
	}
	target := func(name string) string {
		link, err := os.Readlink(filepath.Join(gitDir, name))
		if err != nil {
			return ""
		}
		resolved := resolveAgainst(gitDir, link)
		if filepath.Base(resolved) != name {
			return ""
		}
		return filepath.Dir(resolved)
	}
	want := target(part)
	if want == "" {
		return nil
	}
	var others []string
	for _, name := range storageParts {
		if name != part && target(name) != want {
			others = append(others, name)
		}
	}
	return others
}

// linkedTargetDir returns the common directory that every storage part of gitDir
// links to with its own name, "" if the storage is not linked as a whole, or an
// error if a link could not be read.
func linkedTargetDir(gitDir string) (string, error) {
	if gitDir == "" {
		return "", nil
	}
	common := ""
	for _, name := range storageParts {
		link, err := os.Readlink(filepath.Join(gitDir, name))
		if err != nil {
			if errors.Is(err, syscall.EINVAL) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				return "", nil
			}
			return "", err
		}
		target := resolveAgainst(gitDir, link)
		if filepath.Base(target) != name || common != "" && filepath.Dir(target) != common {
			return "", nil
		}
		common = filepath.Dir(target)
	}
	return common, nil
}

// LinkedStorageMissing reports whether part is one of the linked storage parts of gitDir
// and all five parts link to a directory that is missing or not a Git directory.
func LinkedStorageMissing(gitDir, part string) bool {
	if !slices.Contains(storageParts, part) {
		return false
	}
	common, err := linkedTargetDir(gitDir)
	if err != nil || common == "" {
		return false
	}
	bare, err := checkBareRepository(common)
	return err != nil || !bare
}

// linkedCommonDir returns the Git directory that holds the storage of gitDir, or "" when
// gitDir has its own. git-new-workdir links each part to the same name in that directory.
func linkedCommonDir(gitDir string) (string, error) {
	common, err := linkedTargetDir(gitDir)
	if err != nil || common == "" {
		return "", err
	}
	bare, err := checkBareRepository(common)
	if err != nil {
		return "", err
	}
	if !bare {
		return "", nil
	}
	return common, nil
}

// WorktreeStorageDir holds what lies in refs and info for one work tree only, such as
// refs/bisect. Work trees with linked storage share that too.
func (r Repo) WorktreeStorageDir() string {
	if shared, err := linkedCommonDir(r.GitDir); err == nil && shared != "" {
		return r.CommonDir
	}
	return r.GitDir
}

func readOptionalSingleLine(path string) (line string, exists, ok bool) {
	line, err := readSingleLine(path)
	return line, !errors.Is(err, fs.ErrNotExist), err == nil
}

// errMalformedLine means the file was read and does not hold one line.
var errMalformedLine = errors.New("metadata file does not hold one line")

func readSingleLine(path string) (string, error) {
	raw, err := File(path).Read(MaxRefBytes)
	if err != nil {
		return "", err
	}
	first, rest, cut := strings.Cut(string(raw), "\n")
	if cut && strings.Trim(rest, "\r\n") != "" {
		return "", errMalformedLine
	}
	first = strings.TrimSuffix(first, "\r")
	if strings.TrimSpace(first) == "" {
		return "", errMalformedLine
	}
	return first, nil
}

// CommonDirFromPointer resolves the contents of commondir against its Git directory.
func CommonDirFromPointer(gitDir, contents string) string {
	line, _, _ := strings.Cut(contents, "\n")
	line = strings.TrimSuffix(line, "\r")
	if strings.TrimSpace(line) == "" {
		return ""
	}
	return resolveAgainst(gitDir, line)
}

// resolveAgainst cleans a pointer value, resolving a relative one against base.
func resolveAgainst(base, value string) string {
	if value == "" {
		return ""
	}
	if !filepath.IsAbs(value) {
		value = filepath.Join(base, value)
	}
	return filepath.Clean(value)
}
