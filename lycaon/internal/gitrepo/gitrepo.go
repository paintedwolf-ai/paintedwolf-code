// Package gitrepo discovers repository directories and linked worktree metadata from path facts.
// Discovery does not validate repository contents.
package gitrepo

import (
	"errors"
	"github.com/lycaon/lycaon/internal/fspath"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// dotGit marks a repository top: a directory for an ordinary clone, a pointer file for a
// linked worktree or a submodule.
const dotGit = ".git"

// Repo locates a repository; unreadable metadata leaves GitDir and CommonDir empty.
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
	_, err := os.Lstat(WorktreeEntry(dir))
	return err == nil
}

// WorktreeEntry names the .git directory or pointer for a worktree.
func WorktreeEntry(dir string) string {
	return filepath.Join(dir, dotGit)
}

// Discover returns the repository containing dir, walking up to the filesystem root.
// The second result is false when no ancestor holds a .git entry.
func Discover(dir string) (Repo, bool) {
	root := FindRoot(dir)
	if root == "" {
		return Repo{}, false
	}
	return repoAt(root), true
}

// FindRoot finds the nearest .git entry without opening repository metadata.
func FindRoot(dir string) string {
	cur := CanonicalDir(dir)
	for cur != "" {
		if IsRoot(cur) {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return ""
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

// repoAt fills in the layout for a directory already known to hold a .git entry.
func repoAt(root string) Repo {
	repo := Repo{Root: root}
	dot := WorktreeEntry(root)
	info, err := os.Stat(dot)
	if err != nil {
		// Present to Lstat, unreadable to Stat: a dangling symlink, or an untraversable
		// target. The root stands; the rest does not.
		return repo
	}
	if info.IsDir() {
		repo.GitDir = dot
	} else {
		repo.GitDir = readGitDirPointer(root, dot)
	}
	if repo.GitDir == "" {
		return repo
	}
	repo.RegistryDir = readRegistryDir(repo.GitDir)
	repo.CommonDir = SharedGitDir(repo.RegistryDir)
	return repo
}

// gitDirPrefix is the one line a .git pointer file carries.
const gitDirPrefix = "gitdir:"

// IsGitlinkFile reports whether path is a regular .git file whose first line starts with "gitdir:".
func IsGitlinkFile(path string) bool {
	if filepath.Base(path) != dotGit {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	line, ok := readFirstLine(path)
	return ok && strings.HasPrefix(line, gitDirPrefix)
}

const maxMetadataLineBytes = 8192

func readFirstLine(path string) (string, bool) {
	// #nosec G304 -- path is a discovered .git metadata entry.
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	var buf [maxMetadataLineBytes + 1]byte
	n, err := io.ReadFull(f, buf[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", false
	}
	raw := string(buf[:n])
	if idx := strings.IndexByte(raw, '\n'); idx >= 0 {
		return strings.TrimSuffix(raw[:idx], "\r"), true
	}
	if n > maxMetadataLineBytes {
		return "", false
	}
	return strings.TrimSuffix(raw, "\r"), true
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
// work tree holding it. Anything unparsable returns "" rather than a guess.
func readGitDirPointer(root, dot string) string {
	line, ok := readFirstLine(dot)
	if !ok {
		return ""
	}
	return GitDirFromPointer(root, line)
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

// readCommonDir resolves the shared git directory for gitDir, or "" when it does not
// resolve: gitDir itself would then name a config the repository does not read.
func readCommonDir(gitDir string) string {
	return SharedGitDir(readRegistryDir(gitDir))
}

// SharedGitDir returns the directory that holds the storage of a Git directory: the one
// it is linked to, or itself.
func SharedGitDir(gitDir string) string {
	if shared := linkedCommonDir(gitDir); shared != "" {
		return shared
	}
	return gitDir
}

// readRegistryDir follows the commondir file of a linked worktree. Without one it is
// gitDir itself; one that does not resolve returns "".
func readRegistryDir(gitDir string) string {
	line, exists, ok := readOptionalSingleLine(filepath.Join(gitDir, "commondir"))
	if !exists {
		return gitDir
	}
	if !ok {
		return ""
	}
	return CommonDirFromPointer(gitDir, line)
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
// links to with its own name, or "" if the storage is not linked as a whole.
func linkedTargetDir(gitDir string) string {
	if gitDir == "" {
		return ""
	}
	common := ""
	for _, name := range storageParts {
		link, err := os.Readlink(filepath.Join(gitDir, name))
		if err != nil {
			return ""
		}
		target := resolveAgainst(gitDir, link)
		if filepath.Base(target) != name || common != "" && filepath.Dir(target) != common {
			return ""
		}
		common = filepath.Dir(target)
	}
	return common
}

// LinkedStorageMissing reports whether part is one of the linked storage parts of gitDir
// and all five parts link to a directory that is missing or not a Git directory.
func LinkedStorageMissing(gitDir, part string) bool {
	if !slices.Contains(storageParts, part) {
		return false
	}
	common := linkedTargetDir(gitDir)
	return common != "" && !isBareRepository(common)
}

// linkedCommonDir returns the Git directory that holds the storage of gitDir, or "" when
// gitDir has its own. git-new-workdir links each part to the same name in that directory.
func linkedCommonDir(gitDir string) string {
	common := linkedTargetDir(gitDir)
	if common == "" || !isBareRepository(common) {
		return ""
	}
	return common
}

// WorktreeStorageDir holds what lies in refs and info for one work tree only, such as
// refs/bisect. Work trees with linked storage share that too.
func (r Repo) WorktreeStorageDir() string {
	if linkedCommonDir(r.GitDir) != "" {
		return r.CommonDir
	}
	return r.GitDir
}

func readOptionalSingleLine(path string) (line string, exists, ok bool) {
	// #nosec G304 -- path is a fixed metadata file inside a discovered git directory.
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, false
	}
	if err != nil {
		return "", true, false
	}
	defer func() { _ = f.Close() }()
	var buf [maxMetadataLineBytes + 1]byte
	n, err := io.ReadFull(f, buf[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", true, false
	}
	if n > maxMetadataLineBytes {
		return "", true, false
	}
	raw := string(buf[:n])
	first, rest, cut := strings.Cut(raw, "\n")
	if cut && strings.Trim(rest, "\r\n") != "" {
		return "", true, false
	}
	first = strings.TrimSuffix(first, "\r")
	if strings.TrimSpace(first) == "" {
		return "", true, false
	}
	return first, true, true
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
