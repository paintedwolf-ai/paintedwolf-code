package gitrepo

import (
	"bufio"
	"bytes"
	"errors"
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
	repo, err := repositoryAtPath(path)
	if err != nil {
		return nil, nil, err
	}
	add := func(list *[]string, dir string) error {
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return err
		}
		if !slices.Contains(own, resolved) && !slices.Contains(shared, resolved) {
			*list = append(*list, resolved)
		}
		return nil
	}
	for _, dir := range []string{repo.GitDir, repo.RegistryDir, repo.CommonDir} {
		if err := add(&own, dir); err != nil {
			return nil, nil, err
		}
	}
	objects := filepath.Join(repo.CommonDir, "objects")
	if err := add(&own, objects); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	stores, err := alternates(objects, 0)
	if err != nil {
		return nil, nil, err
	}
	for _, alternate := range stores {
		if err := add(&shared, alternate); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, nil, err
		}
	}
	return own, shared, nil
}

func repositoryAtPath(path string) (Repo, error) {
	if err := checkRoot(path); err == nil {
		return repoAt(path)
	} else if !errors.Is(err, ErrNotRepository) {
		return Repo{}, err
	}
	bare, err := checkBareRepository(path)
	if err != nil {
		return Repo{}, err
	}
	if !bare {
		return Repo{}, ErrNotRepository
	}
	return layoutAt(path, path)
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
func alternates(objects string, depth int) ([]string, error) {
	if depth >= maxAlternateDepth {
		return nil, nil
	}
	raw, err := File(filepath.Join(objects, "info", "alternates")).Read(MaxConfigBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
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
		next, err := alternates(alternate, depth+1)
		if err != nil {
			return nil, err
		}
		out = append(out, next...)
	}
	return out, scanner.Err()
}
