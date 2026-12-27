package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

var errNotRegular = errors.New("promotion requires a regular file and folders without links")

// Only absence below an opened root means that a file isn't there.
func observePromoteFile(root, abs string) (promotePrimarySnapshot, error) {
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return promotePrimarySnapshot{}, err
	}
	tree, err := fseffect.OpenReadRoot(root)
	if err != nil {
		return promotePrimarySnapshot{}, err
	}
	defer func() { _ = tree.Close() }()
	file, parent, dir, err := tree.OpenCanonicalEntry(rel)
	if workspacebaseline.PathGone(err) {
		return promotePrimarySnapshot{}, nil
	}
	if dir || errors.Is(err, fseffect.ErrSymlink) || errors.Is(err, fseffect.ErrInvalidPath) {
		return promotePrimarySnapshot{}, fmt.Errorf("%w: %s", errNotRegular, rel)
	}
	if err != nil {
		return promotePrimarySnapshot{}, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return promotePrimarySnapshot{}, err
	}
	id, err := fspath.FileIdentity(file)
	if err != nil {
		return promotePrimarySnapshot{}, err
	}
	attrs, err := layeredfs.FileXattrs(file)
	if err != nil {
		return promotePrimarySnapshot{}, err
	}
	body, err := io.ReadAll(file)
	if err != nil {
		return promotePrimarySnapshot{}, err
	}
	end, err := file.Stat()
	if err != nil {
		return promotePrimarySnapshot{}, err
	}
	if int64(len(body)) != info.Size() || end.Size() != info.Size() || end.Mode() != info.Mode() || !end.ModTime().Equal(info.ModTime()) {
		return promotePrimarySnapshot{}, fseffect.ErrPredicateChanged
	}
	return promotePrimarySnapshot{exists: true, content: body, mode: info.Mode().Perm(), attrs: attrs, id: id, parent: parent}, nil
}

func (p PromoteRoots) observeProject(task *api.WorkerTask, id promoteIdentity) (promotePrimarySnapshot, error) {
	root, err := p.primaryRootAt(task, id)
	if err != nil {
		return promotePrimarySnapshot{}, err
	}
	return observePromoteFile(root, id.Primary)
}

func (s promotePrimarySnapshot) matches(other promotePrimarySnapshot) bool {
	return s.exists == other.exists && s.id == other.id && s.parent == other.parent && s.mode == other.mode && bytes.Equal(s.content, other.content) && maps.EqualFunc(s.attrs, other.attrs, bytes.Equal)
}

type liveLanding struct {
	project, worker promotePrimarySnapshot
	mode            os.FileMode
	overlap         bool
}

// Earlier baselines recorded modes but not attributes.
func observeLiveLanding(ctx context.Context, p PromoteRoots, id promoteIdentity, project promotePrimarySnapshot, baseline *workspacebaseline.Reader, rel string, choice checkpoint.ResolutionChoice) (*liveLanding, error) {
	worker, err := observePromoteFile(p.BranchRoot, id.Branch)
	if err != nil {
		return nil, err
	}
	result := &liveLanding{project: project, worker: worker, mode: project.mode}
	if !worker.exists {
		return result, nil
	}
	if !project.exists {
		result.mode = worker.mode
		return result, nil
	}
	if baseline == nil {
		return result, nil
	}
	base, found, err := baseline.Lookup(ctx, rel)
	if err != nil {
		return nil, err
	}
	if !found || base.Deleted || !os.FileMode(base.Mode).IsRegular() {
		return result, nil
	}
	result.mode, result.overlap = checkpoint.LandingMode(os.FileMode(base.Mode), worker.mode, project.mode, choice)
	return result, nil
}
