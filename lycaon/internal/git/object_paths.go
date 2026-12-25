package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
)

// ObjectPaths returns where the file or folder that selector names lies in the
// repository at root: every place in the index and HEAD, or for a version that
// is in neither, one place where a commit held it. A commit, a whole tree, an
// empty file, an object no commit holds and a selector Git does not know have
// no paths.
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
	earlier := objectPlace{object: object}
	if status, err := run(&earlier, "rev-list", "--all", "--reflog", "--objects"); err != nil || status != 0 {
		return nil, errors.Join(err, fmt.Errorf("find an earlier Git object's path: status %d", status))
	}
	return earlier.paths, nil
}

// objectPlace reads the lines "OBJECT PATH" of a repository's history and keeps
// the path of one object.
type objectPlace struct {
	object  string
	pending []byte
	paths   []string
}

func (p *objectPlace) Write(raw []byte) (int, error) {
	p.pending = append(p.pending, raw...)
	for {
		line, rest, whole := bytes.Cut(p.pending, []byte("\n"))
		if !whole {
			return len(raw), nil
		}
		if object, name, _ := strings.Cut(string(line), " "); object == p.object && name != "" {
			p.paths = append(p.paths, name)
		}
		p.pending = rest
	}
}
