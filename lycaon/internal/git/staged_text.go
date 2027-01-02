package git

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
)

// StagedText is the text of a file as the index holds it.
type StagedText struct {
	Path string
	// Object names the text in Git's store, which keeps it when the index no
	// longer names it, until Git prunes the store.
	Object  string
	Content RestoreContent
}

// StagedOnly returns what the index holds for paths, which are files or folders
// relative to dir, where neither HEAD nor the file on disk holds the same.
func StagedOnly(ctx context.Context, dir string, paths []string) ([]StagedText, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	head, err := resolveOptionalObjectWithGit(ctx, dir, "HEAD^{commit}")
	if err != nil {
		return nil, err
	}
	uncommitted := []string{"ls-files", "--cached", "-z"}
	if head != "" {
		uncommitted = []string{"--no-optional-locks", "diff", "--cached", "--name-only", "--no-renames", "--relative", "-z", head, "--"}
	}
	// Git compares as it stores, so a file that differs only by the conversion of
	// a checkout is the same.
	lists := [][]string{uncommitted, {"--no-optional-locks", "diff", "--name-only", "--no-renames", "--relative", "-z", "--"}}
	absent := map[string]int{}
	for _, args := range lists {
		differs, err := gitPaths(ctx, dir, args...)
		if err != nil {
			return nil, err
		}
		for _, path := range uniquePaths(differs) {
			absent[path]++
		}
	}
	var only []string
	for path, times := range absent {
		if times == len(lists) && slices.ContainsFunc(paths, func(at string) bool {
			at = filepath.ToSlash(filepath.Clean(at))
			return at == "." || at == path || strings.HasPrefix(path, at+"/")
		}) {
			only = append(only, path)
		}
	}
	slices.Sort(only)
	if len(only) == 0 {
		return nil, nil
	}
	index, err := readOperationIndex(ctx, dir, hermeticOpts(0), only...)
	if err != nil {
		return nil, err
	}
	var staged []StagedText
	for _, path := range only {
		entry, ok := index[operationIndexKey{path, 0}]
		if !ok || !entry.mode.IsRegular() {
			continue
		}
		content, err := readOperationBlob(ctx, dir, entry)
		if err != nil {
			return nil, err
		}
		staged = append(staged, StagedText{Path: path, Object: entry.oid, Content: content})
	}
	return staged, nil
}

// StagedObjects names what the index holds for paths, relative to dir. A path
// that it does not hold, or only as a conflict, is left out.
func StagedObjects(ctx context.Context, dir string, paths []string) (map[string]string, error) {
	objects := map[string]string{}
	if len(paths) == 0 {
		return objects, nil
	}
	index, err := readOperationIndex(ctx, dir, hermeticOpts(0), paths...)
	if err != nil {
		return nil, err
	}
	for _, path := range paths {
		if entry, ok := index[operationIndexKey{path, 0}]; ok {
			objects[path] = entry.oid
		}
	}
	return objects, nil
}
