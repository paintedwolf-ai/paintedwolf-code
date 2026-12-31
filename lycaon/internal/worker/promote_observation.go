package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"time"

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
	if dir {
		_ = file.Close()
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
	hash := sha256.New()
	var body bytes.Buffer
	var sink io.Writer = hash
	if !exceedsPromoteTextLimit(info.Size()) {
		// An existing empty file must stay distinct from a missing one.
		body.Grow(max(1, int(info.Size())))
		sink = io.MultiWriter(hash, &body)
	}
	size, err := io.Copy(sink, io.LimitReader(file, info.Size()+1))
	if err != nil {
		return promotePrimarySnapshot{}, err
	}
	end, err := file.Stat()
	if err != nil {
		return promotePrimarySnapshot{}, err
	}
	if size != info.Size() || end.Size() != info.Size() || end.Mode() != info.Mode() || !end.ModTime().Equal(info.ModTime()) {
		return promotePrimarySnapshot{}, fseffect.ErrPredicateChanged
	}
	return promotePrimarySnapshot{exists: true, content: body.Bytes(), size: size, sha256: hex.EncodeToString(hash.Sum(nil)), mode: info.Mode().Perm(), attrs: attrs, id: id, parent: parent}, nil
}

func (p PromoteRoots) observeProject(task *api.WorkerTask, id promoteIdentity) (promotePrimarySnapshot, error) {
	root, err := p.primaryRootAt(task, id)
	if err != nil {
		return promotePrimarySnapshot{}, err
	}
	return observePromoteFile(root, id.Primary)
}

func (s promotePrimarySnapshot) matches(other promotePrimarySnapshot) bool {
	return s.exists == other.exists && s.id == other.id && s.parent == other.parent && s.mode == other.mode && s.size == other.size && s.sha256 == other.sha256 && bytes.Equal(s.content, other.content) && maps.EqualFunc(s.attrs, other.attrs, bytes.Equal)
}

type promoteEntrySnapshot struct {
	exists     bool
	kind       fs.FileMode
	perm       os.FileMode
	obs        fspath.FileObservation
	modTime    time.Time
	parentID   fspath.AllocationIdentity
	linkTarget string
}

func (s promoteEntrySnapshot) matches(other promoteEntrySnapshot) bool {
	if s.exists != other.exists {
		return false
	}
	if !s.exists {
		return true
	}
	if s.parentID != other.parentID || s.kind != other.kind || s.perm != other.perm {
		return false
	}
	if s.obs.Known || other.obs.Known {
		if !s.obs.Known || !other.obs.Known || s.obs.Identity != other.obs.Identity {
			return false
		}
	}
	if s.kind == fs.ModeDir {
		return true
	}
	if s.obs.Known {
		if s.obs.Size != other.obs.Size || s.obs.Changed != other.obs.Changed {
			return false
		}
	} else if !s.modTime.Equal(other.modTime) {
		return false
	}
	if s.kind == fs.ModeSymlink {
		return s.linkTarget == other.linkTarget
	}
	return true
}

// observePromoteEntry inspects an entry from its held parent without following links or reading content.
func observePromoteEntry(root, abs string) (promoteEntrySnapshot, error) {
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return promoteEntrySnapshot{}, err
	}
	rootDir, err := os.OpenRoot(root)
	if err != nil {
		return promoteEntrySnapshot{}, fmt.Errorf("observe %q: %w", rel, err)
	}
	defer func() { _ = rootDir.Close() }()
	chain := fspath.ParentChain{Root: rootDir}
	defer chain.Close()
	parent, err := chain.Parent(rel, false)
	if err != nil {
		return promoteEntrySnapshot{}, fmt.Errorf("observe %q: %w", rel, err)
	}
	if parent == nil {
		return promoteEntrySnapshot{}, nil
	}
	parentInfo, err := parent.Stat(".")
	if err != nil {
		return promoteEntrySnapshot{}, fmt.Errorf("observe %q: %w", rel, err)
	}
	name := filepath.Base(rel)
	info, err := parent.Lstat(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return promoteEntrySnapshot{}, nil
		}
		return promoteEntrySnapshot{}, fmt.Errorf("observe %q: %w", rel, err)
	}
	out := promoteEntrySnapshot{
		exists:   true,
		kind:     info.Mode().Type(),
		perm:     info.Mode().Perm(),
		obs:      fspath.ObserveFile(info),
		modTime:  info.ModTime(),
		parentID: fspath.ObserveFile(parentInfo).Identity,
	}
	if out.kind == fs.ModeSymlink {
		target, err := parent.Readlink(name)
		if err != nil {
			return promoteEntrySnapshot{}, fmt.Errorf("observe %q: %w", rel, err)
		}
		out.linkTarget = target
	}
	return out, nil
}

func (p PromoteRoots) observeProjectEntry(task *api.WorkerTask, id promoteIdentity) (promoteEntrySnapshot, error) {
	root, err := p.primaryRootAt(task, id)
	if err != nil {
		return promoteEntrySnapshot{}, err
	}
	return observePromoteEntry(root, id.Primary)
}

func observeLiveEntry(p PromoteRoots, task *api.WorkerTask, id promoteIdentity) (*liveLanding, error) {
	project, err := p.observeProjectEntry(task, id)
	if err != nil {
		return nil, err
	}
	worker, err := observePromoteEntry(p.BranchRoot, id.Branch)
	if err != nil {
		return nil, err
	}
	return &liveLanding{entryOnly: true, projectEntry: project, workerEntry: worker}, nil
}

type liveLanding struct {
	project, worker promotePrimarySnapshot
	workerPath      string
	mode            os.FileMode
	overlap         bool
	entryOnly       bool
	projectEntry    promoteEntrySnapshot
	workerEntry     promoteEntrySnapshot
}

// Earlier baselines recorded modes but not attributes.
func observeLiveLanding(ctx context.Context, p PromoteRoots, id promoteIdentity, project promotePrimarySnapshot, baseline *workspacebaseline.Reader, rel string, choice checkpoint.ResolutionChoice) (*liveLanding, error) {
	worker, err := observePromoteFile(p.BranchRoot, id.Branch)
	if err != nil {
		return nil, err
	}
	result := &liveLanding{workerPath: id.Branch, project: project, worker: worker, mode: project.mode}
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

func (l *liveLanding) createsDirectory() bool {
	return l != nil && l.entryOnly && l.workerEntry.kind.IsDir() && !l.projectEntry.exists
}
