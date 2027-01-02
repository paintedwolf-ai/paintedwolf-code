package checkpoint

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// DetachedHeadRef is the name under which a checkpoint keeps the commit of a HEAD that is on no branch.
const DetachedHeadRef = "HEAD"

// RepositoryKey names one repository of a worker's folders: a root's own by the root's ID, and one
// further down by the root's ID and its folder.
func RepositoryKey(rootID, rel string) string {
	if rel == "" || rel == "." {
		return rootID
	}
	return rootID + "/" + rel
}

// SplitRepositoryKey is the root and the folder of a repository; a root's own is at ".".
func SplitRepositoryKey(key string) (rootID, rel string, err error) {
	rootID, rel, inner := strings.Cut(key, "/")
	if !inner {
		rel = "."
	}
	if !safeComponent(rootID) || inner && (rel == "." || path.Clean(rel) != rel || !filepath.IsLocal(filepath.FromSlash(rel))) {
		return "", "", fmt.Errorf("%w: git repository %q", ErrInvalidManifest, key)
	}
	return rootID, rel, nil
}

// RepositoryDirName is a repository's key as one file name.
func RepositoryDirName(key string) string {
	rootID, rel, inner := strings.Cut(key, "/")
	if !inner {
		return key
	}
	sum := sha256.Sum256([]byte(rel))
	return rootID + ".inner-" + hex.EncodeToString(sum[:8])
}

// innerFirst orders repositories so that each comes before the one around it.
func innerFirst(repositories map[string]RootGitRefs) []string {
	return slices.SortedFunc(maps.Keys(repositories), func(a, b string) int {
		if depth := strings.Count(b, "/") - strings.Count(a, "/"); depth != 0 {
			return depth
		}
		return strings.Compare(a, b)
	})
}

// repositoryFolder is where the project has the repository. It reports false when the project has none
// there, also when a link on the way leads somewhere else.
func repositoryFolder(rootDir, rel string) (string, bool, error) {
	dir := rootDir
	if rel != "." {
		for name := range strings.SplitSeq(rel, "/") {
			dir = filepath.Join(dir, name)
			info, err := os.Lstat(dir)
			if errors.Is(err, fs.ErrNotExist) || err == nil && !info.IsDir() {
				return "", false, nil
			}
			if err != nil {
				return "", false, err
			}
		}
	}
	found, err := checkGitRepoDir(dir)
	return dir, found, err
}
