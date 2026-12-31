package git

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/contextio"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/sourceblob"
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
	object, err := ResolveOptionalObject(ctx, root, selector)
	if err != nil || object == "" {
		return nil, "", err
	}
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
		if ctx.Err() == nil && (errors.Is(err, exec.ErrTimeout) || errors.Is(err, context.DeadlineExceeded)) {
			return nil, object, nil
		}
		return nil, "", err
	}
	if length < 0 && !found {
		// Whole trees have no path field in Git's object walk. Verify the
		// object is a commit root before treating it as the repository.
		roots, err := list("rev-list", "--all", "--reflog", "--no-commit-header", "--format=%T")
		if err != nil {
			return nil, "", err
		}
		if slices.Contains(strings.Fields(roots), object) {
			return nil, "", nil
		}
	}
	if found {
		paths = append(paths, earlier)
	}
	if length >= 0 {
		same, err := filesNowHolding(ctx, root, object, length, list)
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
func filesNowHolding(ctx context.Context, root, object string, length int64, list func(...string) (string, error)) ([]string, error) {
	listed, err := list("ls-files", "--modified", "--others", "-z")
	if err != nil {
		return nil, err
	}
	tree, err := fseffect.OpenReadRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tree.Close() }()
	var same []string
	for name := range strings.SplitSeq(listed, "\x00") {
		if name == "" || slices.Contains(same, name) {
			continue
		}
		rel := filepath.FromSlash(name)
		info, err := tree.Stat(rel, false, nil)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode.IsRegular() || info.Size != length {
			continue
		}
		file, _, err := tree.OpenCanonicalFile(rel)
		if err != nil {
			return nil, err
		}
		short, long := sourceblob.GitBlobHashers(length)
		hash := short
		if len(object) == long.Size()*2 {
			hash = long
		}
		n, err := io.Copy(hash, contextio.Reader{Context: ctx, Source: io.LimitReader(file, length+1)})
		_ = file.Close()
		if err != nil {
			return nil, err
		}
		if n == length && hex.EncodeToString(hash.Sum(nil)) == object {
			same = append(same, name)
		}
	}
	return same, nil
}
