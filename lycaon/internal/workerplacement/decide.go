package workerplacement

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
)

// NotClonableReason is the typed fact behind a not-clonable decision.
type NotClonableReason string

const (
	ReasonRootsSpanVolumes    NotClonableReason = "roots_span_volumes"
	ReasonVolumeCannotClone   NotClonableReason = "volume_cannot_clone"
	ReasonVolumeRootInRoot    NotClonableReason = "volume_root_inside_attached_root"
	ReasonVolumeRootReadOnly  NotClonableReason = "volume_root_unwritable"
	ReasonVolumeNotIdentified NotClonableReason = "volume_not_identified"
	// ReasonFolderNotPrivate is a directory at the folder's predictable name that
	// is a link, not this user's, or open to others.
	ReasonFolderNotPrivate       NotClonableReason = "placement_folder_not_private"
	ReasonFolderUnrecognized     NotClonableReason = "placement_folder_unrecognized"
	ReasonVolumeIgnoresOwnership NotClonableReason = "volume_ignores_ownership"
)

// ErrFolderNotPrivate refuses a placement folder another user could read or replace.
var ErrFolderNotPrivate = errors.New("worker placement folder is not private to this user")

// ErrFolderUnrecognized leaves a folder without proof of ownership untouched.
var ErrFolderUnrecognized = errors.New("unrecognized worker placement folder")

// ErrVolumeIgnoresOwnership refuses a volume that cannot keep a folder private.
var ErrVolumeIgnoresOwnership = errors.New("volume ignores file ownership")

// ErrNoLocationOutsideRoots means the attached roots cover every location the
// engine could use, such as a root attached at /.
var ErrNoLocationOutsideRoots = errors.New("no worker branch location outside the attached roots")

// ErrInsideAttachedRoot refuses a placement inside an attached root.
var ErrInsideAttachedRoot = errors.New("worker branch placement is inside an attached root")

// Request carries the facts of one worker's placement.
type Request struct {
	StateRoot  string
	ProjectKey string
	JobID      string
	// StateBranches is the branch base in the state folder.
	StateBranches string
	// AttachedRoots are every project and source root of the worker.
	AttachedRoots []string
	// SourceRoots are the trees preparation reads.
	SourceRoots []string
	// Probe reports whether the sources can clone into dir.
	Probe func(ctx context.Context, dir string) (bool, error)
}

// Decision says where a branch goes and whether it is expected to clone.
type Decision struct {
	// Base is the branch base: the state folder's or a placement folder's.
	Base           string
	Folder         *Folder
	Clonable       bool
	Reason         NotClonableReason
	reservedBranch string
}

// AssertOutsideRoots is the one rule every placement passes.
func AssertOutsideRoots(path string, roots []string) error {
	if insideAny(path, roots) {
		return fmt.Errorf("%w: %s", ErrInsideAttachedRoot, path)
	}
	return nil
}

func insideAny(path string, roots []string) bool {
	canonical := fspath.CanonicalPath(path)
	for _, root := range roots {
		if atOrUnder(canonical, fspath.CanonicalPath(root)) {
			return true
		}
	}
	return false
}

func atOrUnder(path, root string) bool {
	if root == "" {
		return false
	}
	if path == root {
		return true
	}
	return strings.HasPrefix(path, strings.TrimSuffix(root, string(filepath.Separator))+string(filepath.Separator))
}

// Decide resumes a reservation before considering a new location. The caller
// serializes preparations of the same job across this decision and its use.
func Decide(ctx context.Context, req Request) (Decision, error) {
	registry, err := Load(req.StateRoot)
	if err != nil {
		return Decision{}, err
	}
	if id, ok := registry.Branches[BranchKey(req.ProjectKey, req.JobID)]; ok {
		folder, found := registry.folder(id)
		if !found || !Reachable(folder) {
			return Decision{}, fmt.Errorf("reserved placement folder unavailable: %s", id)
		}
		if err := AssertOutsideRoots(folder.Path, req.AttachedRoots); err != nil {
			return Decision{}, err
		}
		decision, err := reserve(ctx, req, folder.Path, folder.Kind)
		if err != nil {
			return Decision{}, err
		}
		if _, reason := sourcesVolume(req.SourceRoots); reason != "" {
			decision.Reason = reason
			return decision, nil
		}
		return qualify(ctx, req, decision)
	}
	stateBase := req.StateBranches
	volume, reason := sourcesVolume(req.SourceRoots)
	if reason != "" {
		return notClonable(ctx, req, stateBase, reason)
	}
	stateVolume, stateErr := volumeOf(existingAncestor(req.StateRoot))
	if stateErr == nil && stateVolume.ID == volume.ID && !insideAny(stateBase, req.AttachedRoots) {
		if err := os.MkdirAll(stateBase, 0o700); err != nil {
			return Decision{}, err
		}
		supported, err := req.Probe(ctx, stateBase)
		if err != nil {
			return Decision{}, err
		}
		if supported {
			return Decision{Base: stateBase, Clonable: true}, nil
		}
		return notClonable(ctx, req, stateBase, ReasonVolumeCannotClone)
	}
	return atVolumeRoot(ctx, req, stateBase, volume)
}

func atVolumeRoot(ctx context.Context, req Request, stateBase string, volume Volume) (Decision, error) {
	path := filepath.Join(volume.Root, enginepaths.WorkerPlacementDirName(os.Getuid(), req.StateRoot))
	if insideAny(path, req.AttachedRoots) {
		return notClonable(ctx, req, stateBase, ReasonVolumeRootInRoot)
	}
	decision, err := reserve(ctx, req, path, KindVolumeRoot)
	switch {
	case errors.Is(err, errReservation):
		return Decision{}, err
	case errors.Is(err, ErrVolumeIgnoresOwnership):
		return notClonable(ctx, req, stateBase, ReasonVolumeIgnoresOwnership)
	case errors.Is(err, ErrFolderUnrecognized):
		return notClonable(ctx, req, stateBase, ReasonFolderUnrecognized)
	case errors.Is(err, ErrFolderNotPrivate):
		return notClonable(ctx, req, stateBase, ReasonFolderNotPrivate)
	case err != nil && unwritable(err):
		return notClonable(ctx, req, stateBase, ReasonVolumeRootReadOnly)
	case err != nil:
		return Decision{}, err
	}
	return qualify(ctx, req, decision)
}

func qualify(ctx context.Context, req Request, decision Decision) (Decision, error) {
	supported, err := req.Probe(ctx, decision.Base)
	if err != nil {
		return Decision{}, errors.Join(err, decision.Rollback(ctx, req.StateRoot))
	}
	if !supported {
		if decision.reservedBranch == "" {
			decision.Reason = ReasonVolumeCannotClone
			return decision, nil
		}
		if err := decision.Rollback(ctx, req.StateRoot); err != nil {
			return Decision{}, err
		}
		return notClonable(ctx, req, req.StateBranches, ReasonVolumeCannotClone)
	}
	decision.Clonable = true
	return decision, nil
}

func unwritable(err error) bool {
	return errors.Is(err, fs.ErrPermission) || readOnlyFilesystem(err)
}

// notClonable keeps today's strategies. The tree still stays out of every root,
// so the state folder is used unless a root holds it, then /var/tmp. A cleaner may
// remove a long-paused unsealed tree there. Sibling folders of a project are never
// candidates, because they can land in a synced tree.
func notClonable(ctx context.Context, req Request, stateBase string, reason NotClonableReason) (Decision, error) {
	if !insideAny(stateBase, req.AttachedRoots) {
		return Decision{Base: stateBase, Reason: reason}, nil
	}
	name := enginepaths.WorkerPlacementDirName(os.Getuid(), req.StateRoot)
	var candidates []string
	for _, parent := range fallbackParents() {
		path := filepath.Join(parent, name)
		if insideAny(path, req.AttachedRoots) || isSiblingOfRoot(path, req.AttachedRoots) || filesystemIsVolatile(parent) {
			continue
		}
		candidates = append(candidates, path)
	}
	return reserveOutsideRoots(ctx, req, reason, candidates)
}

func reserveOutsideRoots(ctx context.Context, req Request, reason NotClonableReason, candidates []string) (Decision, error) {
	var unrecognized error
	for _, path := range candidates {
		decision, err := reserve(ctx, req, path, KindOutsideRoots)
		if err != nil {
			if errors.Is(err, errReservation) {
				return Decision{}, err
			}
			if errors.Is(err, ErrFolderUnrecognized) {
				unrecognized = err
				continue
			}
			if unwritable(err) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrFolderNotPrivate) || errors.Is(err, ErrVolumeIgnoresOwnership) {
				continue
			}
			return Decision{}, err
		}
		decision.Reason = reason
		return decision, nil
	}
	return Decision{}, errors.Join(fmt.Errorf("%w: %v", ErrNoLocationOutsideRoots, req.AttachedRoots), unrecognized)
}

func isSiblingOfRoot(path string, roots []string) bool {
	parent := filepath.Dir(fspath.CanonicalPath(path))
	for _, root := range roots {
		if filepath.Dir(fspath.CanonicalPath(root)) == parent {
			return true
		}
	}
	return false
}

func sourcesVolume(sources []string) (Volume, NotClonableReason) {
	var first Volume
	for i, source := range sources {
		volume, err := volumeOf(existingAncestor(source))
		if err != nil {
			return Volume{}, ReasonVolumeNotIdentified
		}
		if i == 0 {
			first = volume
			continue
		}
		if volume.ID != first.ID {
			return Volume{}, ReasonRootsSpanVolumes
		}
	}
	if len(sources) == 0 {
		return Volume{}, ReasonVolumeNotIdentified
	}
	return first, ""
}

func existingAncestor(path string) string {
	current := fspath.CanonicalPath(path)
	for {
		if _, err := os.Stat(current); err == nil {
			return current
		}
		parent := filepath.Dir(current)
		if parent == current {
			return current
		}
		current = parent
	}
}
