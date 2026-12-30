package gitrepo

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// maxAlternateDepth matches Git's own limit on chained alternates.
const maxAlternateDepth = 5

// RepositoryDirs are the directories Git uses when it opens path as a
// repository, symlinks resolved: own holds its git directory, the registry
// directory its commondir names, the common directory holding its storage, and
// the object store; shared holds every alternate object store, which Git only
// reads. The error is ErrNotRepository when path is neither a work tree nor a
// bare repository.
func RepositoryDirs(path string) (own, shared []string, err error) {
	path = filepath.Clean(path)
	// Git follows a .git symlink, to a directory or to a gitfile.
	gitDir, err := gitDirAt(path)
	if err != nil {
		if _, statErr := os.Stat(WorktreeEntry(path)); !errors.Is(statErr, fs.ErrNotExist) && !errors.Is(statErr, syscall.ENOTDIR) {
			return nil, nil, err
		}
		bare, bareErr := checkBareRepository(path)
		if bareErr != nil {
			return nil, nil, bareErr
		}
		if !bare {
			return nil, nil, ErrNotRepository
		}
		gitDir = path
	}
	registryDir, err := readRegistryDir(gitDir)
	if err != nil {
		return nil, nil, err
	}
	commonDir, err := SharedGitDir(registryDir)
	if err != nil {
		return nil, nil, err
	}
	add := func(list *[]string, dir string) {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil && !slices.Contains(own, resolved) && !slices.Contains(shared, resolved) {
			*list = append(*list, resolved)
		}
	}
	objects := filepath.Join(commonDir, "objects")
	for _, dir := range []string{gitDir, registryDir, commonDir, objects} {
		add(&own, dir)
	}
	for _, alternate := range alternates(objects, 0) {
		add(&shared, alternate)
	}
	if len(own) == 0 {
		return nil, nil, fmt.Errorf("resolve the directories of %s", path)
	}
	return own, shared, nil
}

func isBareRepository(path string) bool {
	bare, err := checkBareRepository(path)
	return err == nil && bare
}

func checkBareRepository(path string) (bool, error) {
	for _, name := range []string{"objects", "refs"} {
		if _, err := os.Stat(filepath.Join(path, name)); err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				return false, nil
			}
			return false, err
		}
	}
	// HEAD can be a link that names a branch without leading to a file.
	if _, err := os.Lstat(filepath.Join(path, "HEAD")); err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// alternates lists the object stores objects/info/alternates names, each
// relative to the object store that names it, and theirs in turn.
func alternates(objects string, depth int) []string {
	if depth >= maxAlternateDepth {
		return nil
	}
	raw, err := File(filepath.Join(objects, "info", "alternates")).Read(MaxConfigBytes)
	if err != nil {
		return nil
	}
	var out []string
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Git C-quotes an alternate whose path needs it.
		if strings.HasPrefix(line, `"`) {
			unquoted, err := strconv.Unquote(line)
			if err != nil {
				continue
			}
			line = unquoted
		}
		alternate := resolveAgainst(objects, line)
		out = append(out, alternate)
		out = append(out, alternates(alternate, depth+1)...)
	}
	return out
}
