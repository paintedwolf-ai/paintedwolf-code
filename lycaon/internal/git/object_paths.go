package git

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
)

// ObjectPaths returns where the file or folder that selector names lies in the
// repository at root: in the index and HEAD, or for a version that is in
// neither, wherever a commit placed it. A commit, a whole tree, an empty file
// and a selector Git does not know have no paths.
func ObjectPaths(ctx context.Context, root, selector string) ([]string, error) {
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
		return nil, err
	}
	object := strings.TrimSpace(resolved.String())
	kind, err := list("cat-file", "-t", object)
	if err != nil {
		return nil, err
	}
	switch strings.TrimSpace(kind) {
	case "blob":
		size, err := list("cat-file", "-s", object)
		if err != nil || strings.TrimSpace(size) == "0" {
			return nil, err
		}
	case "tree":
	default:
		return nil, nil
	}
	var paths []string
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
		return nil, err
	}
	add(index)
	head, err := ResolveOptionalObject(ctx, root, "HEAD^{tree}")
	if err != nil {
		return nil, err
	}
	if head == object {
		return nil, nil
	}
	if head != "" {
		entries, err := list("ls-tree", "-r", "-t", "--full-tree", "-z", head)
		if err != nil {
			return nil, err
		}
		add(entries)
	}
	if len(paths) > 0 {
		return paths, nil
	}
	earlier, err := list("log", "--all", "--reflog", "--no-renames", "-t", "--name-only", "-z", "--format=", "--find-object="+object)
	if err != nil {
		return nil, err
	}
	for name := range strings.SplitSeq(earlier, "\x00") {
		if name = strings.TrimPrefix(name, "\n"); name != "" && !slices.Contains(paths, name) {
			paths = append(paths, name)
		}
	}
	return paths, nil
}
