package git

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
)

// ObjectPaths returns where the file or folder that selector names lies in the
// repository at root: every place in the index and HEAD, or for a version that
// is in neither, a place where a commit held it and every file that has its
// contents now. An object with none of these is unplaced. A commit, a whole
// tree, an empty file and a selector Git does not know have neither.
func ObjectPaths(ctx context.Context, root, selector string) (paths []string, unplaced string, err error) {
	ctx = gitexec.WithHostPurpose(ctx, "object_paths")
	run := func(out io.Writer, args ...string) (int, error) {
		_, status, err := gitexec.RunTo(ctx, root, args, gitexec.Opts{Profile: gitexec.ProfileHermetic, Timeout: ReadCommandTimeout}, out)
		return status, err
	}
	list := func(args ...string) (string, error) {
		var out bytes.Buffer
		status, err := run(&out, args...)
		if err == nil && status != 0 {
			err = fmt.Errorf("find a Git object's path: git %s: status %d", args[0], status)
		}
		return out.String(), err
	}
	var resolved bytes.Buffer
	if status, err := run(&resolved, "rev-parse", "--verify", "--quiet", "--end-of-options", selector); err != nil || status != 0 {
		return nil, "", err
	}
	object := strings.TrimSpace(resolved.String())
	kind, err := list("cat-file", "-t", object)
	if err != nil {
		return nil, "", err
	}
	length := int64(-1)
	switch strings.TrimSpace(kind) {
	case "blob":
		size, err := list("cat-file", "-s", object)
		if err != nil || strings.TrimSpace(size) == "0" {
			return nil, "", err
		}
		length, err = strconv.ParseInt(strings.TrimSpace(size), 10, 64)
		if err != nil {
			return nil, "", fmt.Errorf("read a Git object's size: %w", err)
		}
	case "tree":
	default:
		return nil, "", nil
	}
	add := func(records string) {
		for record := range strings.SplitSeq(records, "\x00") {
			entry, name, ok := strings.Cut(record, "\t")
			if ok && slices.Contains(strings.Fields(entry), object) && !slices.Contains(paths, name) {
				paths = append(paths, name)
			}
		}
	}
	index, err := list("ls-files", "--stage", "--full-name", "-z")
	if err != nil {
		return nil, "", err
	}
	add(index)
	head, err := ResolveOptionalObject(ctx, root, "HEAD^{tree}")
	if err != nil {
		return nil, "", err
	}
	if head == object {
		return nil, "", nil
	}
	if head != "" {
		entries, err := list("ls-tree", "-r", "-t", "--full-tree", "-z", head)
		if err != nil {
			return nil, "", err
		}
		add(entries)
	}
	if len(paths) > 0 {
		return paths, "", nil
	}
	earlier, found, err := historyPath(ctx, root, object)
	if err != nil {
		return nil, "", err
	}
	if found && earlier == "" {
		return nil, "", nil
	}
	if found {
		paths = append(paths, earlier)
	}
	if length >= 0 {
		same, err := filesNowHolding(ctx, root, object, length)
		if err != nil {
			return nil, "", err
		}
		paths = append(paths, same...)
	}
	if len(paths) == 0 {
		unplaced = object
	}
	return paths, unplaced, nil
}

// filesNowHolding returns the changed, untracked and ignored files of the
// working tree whose contents are the object of that length.
func filesNowHolding(ctx context.Context, root, object string, length int64) ([]string, error) {
	opts := gitexec.Opts{Profile: gitexec.ProfileHermetic, Timeout: ReadCommandTimeout}
	read := func(args ...string) (string, error) {
		var out bytes.Buffer
		_, status, err := gitexec.RunTo(ctx, root, args, opts, &out)
		if err == nil && status != 0 {
			err = fmt.Errorf("find the files that hold a Git object: git %s: status %d", args[0], status)
		}
		return out.String(), err
	}
	listed, err := read("ls-files", "--modified", "--others", "-z")
	if err != nil {
		return nil, err
	}
	var same []string
	for name := range strings.SplitSeq(strings.TrimSuffix(listed, "\x00"), "\x00") {
		info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(name)))
		if err != nil || !info.Mode().IsRegular() || info.Size() != length || slices.Contains(same, name) {
			continue
		}
		hashed, err := read("hash-object", "--", name)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(hashed) == object {
			same = append(same, name)
		}
	}
	return same, nil
}
