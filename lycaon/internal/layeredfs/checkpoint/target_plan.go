package checkpoint

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// ErrSharedTarget refuses two different changes to one place in the target.
var ErrSharedTarget = errors.New("checkpoint: two different changes to one target")

// SharedTarget is one place in the target that two different changes reach by two paths.
type SharedTarget struct {
	First, Second layeredfs.QualifiedPath
}

// FindSharedTargets reports the changes a transaction over roots would refuse with ErrSharedTarget.
func FindSharedTargets(roots map[string]string, changes []PlannedChange) ([]SharedTarget, error) {
	tree := &promotionTargets{roots: roots}
	tree.holdRoots()
	defer tree.releaseRoots()
	plan := newTargetPlan(tree, map[string]string{})
	for _, change := range changes {
		if err := plan.place(change); err != nil {
			return nil, err
		}
	}
	return plan.sharedTargets(), nil
}

// targetPlan gives every change of a landing one name for its target: where the target lies once
// the changes before it are in place. A target's own last component is never followed, so a change
// to a link names the link.
type targetPlan struct {
	tree    *promotionTargets
	rootIDs map[string]string
	links   map[layeredfs.QualifiedPath]string
	placed  []placedChange
	at      map[layeredfs.QualifiedPath]int
	shared  []SharedTarget
}

type placedChange struct {
	asked  layeredfs.QualifiedPath
	change PlannedChange
}

// newTargetPlan names each root by the first ID that locations holds for its directory, and adds
// the directories it does not hold yet.
func newTargetPlan(tree *promotionTargets, locations map[string]string) *targetPlan {
	plan := &targetPlan{tree: tree, rootIDs: map[string]string{}, links: map[layeredfs.QualifiedPath]string{}, at: map[layeredfs.QualifiedPath]int{}}
	resolvedByRaw := make(map[string]string, len(tree.roots))
	for _, id := range slices.Sorted(maps.Keys(tree.roots)) {
		raw := tree.roots[id]
		location, ok := resolvedByRaw[raw]
		if !ok {
			location = raw
			if resolved, err := filepath.EvalSymlinks(raw); err == nil {
				location = resolved
			}
			resolvedByRaw[raw] = location
		}
		if _, seen := locations[location]; !seen {
			locations[location] = id
		}
		plan.rootIDs[id] = locations[location]
	}
	return plan
}

// place names a change and takes it into account for the changes after it.
func (p *targetPlan) place(change PlannedChange) error {
	asked := change.Path
	var err error
	if change.Path, err = p.locate(asked); err != nil {
		return err
	}
	if change.HardLinkSource != nil {
		source, err := p.locate(*change.HardLinkSource)
		if err != nil {
			return err
		}
		change.HardLinkSource = &source
	}
	linksToItself := change.Action == ActionHardLink && change.HardLinkSource != nil && *change.HardLinkSource == change.Path
	if change.Action == ActionNoop || linksToItself {
		return nil
	}
	if i, known := p.at[change.Path]; known {
		if !sameOutcome(p.placed[i].change, change) {
			p.shared = append(p.shared, SharedTarget{First: p.placed[i].asked, Second: asked})
		}
		return nil
	}
	p.at[change.Path] = len(p.placed)
	p.placed = append(p.placed, placedChange{asked: asked, change: change})
	return nil
}

// changes are the placed changes under their targets' names, each target once.
func (p *targetPlan) changes() []PlannedChange {
	out := make([]PlannedChange, 0, len(p.placed))
	for _, placed := range p.placed {
		out = append(out, placed.change)
	}
	return out
}

// sharedTargets also reports a folder that one change removes while another, by a different path,
// leaves something in it.
func (p *targetPlan) sharedTargets() []SharedTarget {
	shared := slices.Clone(p.shared)
	for _, placed := range p.placed {
		if placed.change.Action == ActionDelete {
			continue
		}
		for folder := range foldersAbove(placed.change.Path) {
			i, known := p.at[folder]
			if known && removesTree(p.placed[i].change.Action) && !isBeneath(placed.asked, p.placed[i].asked) {
				shared = append(shared, SharedTarget{First: p.placed[i].asked, Second: placed.asked})
			}
		}
	}
	return shared
}

// locate follows the links among a path's folders. Folders that do not exist yet keep their names.
func (p *targetPlan) locate(path layeredfs.QualifiedPath) (layeredfs.QualifiedPath, error) {
	rootID, known := p.rootIDs[path.RootID]
	if !known {
		return path, layeredfs.ErrInvalidRoot
	}
	const maxLinks = 255
	folder := layeredfs.QualifiedPath{RootID: rootID, Rel: "."}
	ahead := strings.Split(filepath.Dir(path.Rel), string(filepath.Separator))
	for followed := 0; len(ahead) > 0; {
		part := ahead[0]
		ahead = ahead[1:]
		if part == "" || part == "." {
			continue
		}
		next := filepath.Join(folder.Rel, part)
		if !filepath.IsLocal(next) {
			return path, fmt.Errorf("%w: the folder of %s is outside its root", layeredfs.ErrInvalidRoot, pathKey(path))
		}
		if part == ".." {
			folder.Rel = next
			continue
		}
		link, err := p.linkAt(layeredfs.QualifiedPath{RootID: rootID, Rel: next})
		if err != nil {
			return path, err
		}
		if link == "" {
			folder.Rel = next
			continue
		}
		if filepath.IsAbs(link) {
			return path, fmt.Errorf("%w: the folder of %s is outside its root", layeredfs.ErrInvalidRoot, pathKey(path))
		}
		if followed++; followed > maxLinks {
			return path, fmt.Errorf("%w: %s", syscall.ELOOP, pathKey(path))
		}
		ahead = append(strings.Split(link, string(filepath.Separator)), ahead...)
	}
	return layeredfs.QualifiedPath{RootID: rootID, Rel: filepath.Join(folder.Rel, filepath.Base(path.Rel))}, nil
}

// linkAt is where a link at path leads once the placed changes are made, or empty without one.
func (p *targetPlan) linkAt(path layeredfs.QualifiedPath) (string, error) {
	if i, known := p.at[path]; known {
		switch change := p.placed[i].change; change.Action {
		case ActionSymlink:
			return change.LinkTarget, nil
		case ActionDelete, ActionMkdir, ActionReplaceWithDirectory, ActionReplaceDirWithRegular, ActionWriteRegular, ActionHardLink, ActionNoop:
			return "", nil
		}
	}
	for folder := range foldersAbove(path) {
		if i, known := p.at[folder]; known && removesTree(p.placed[i].change.Action) {
			return "", nil
		}
	}
	return p.currentLink(path)
}

// currentLink is where a link at path leads now, or empty without one.
func (p *targetPlan) currentLink(path layeredfs.QualifiedPath) (string, error) {
	if link, known := p.links[path]; known {
		return link, nil
	}
	root, err := p.tree.openTargetRoot(path.RootID)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	link := ""
	info, err := root.Lstat(path.Rel)
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
	case err != nil:
		return "", err
	case info.Mode()&fs.ModeSymlink != 0:
		if link, err = root.Readlink(path.Rel); err != nil {
			return "", err
		}
	}
	p.links[path] = link
	return link, nil
}

// replacesLinkAbove reports that a placed change puts something else where a link among path's
// folders is now, so nothing exists at path yet, whatever the link leads to.
func (p *targetPlan) replacesLinkAbove(path layeredfs.QualifiedPath) (bool, error) {
	for folder := range foldersAbove(path) {
		if i, known := p.at[folder]; !known || p.placed[i].change.Action == ActionSymlink {
			continue
		}
		link, err := p.currentLink(folder)
		if err != nil || link != "" {
			return err == nil, err
		}
	}
	return false, nil
}

func foldersAbove(path layeredfs.QualifiedPath) func(yield func(layeredfs.QualifiedPath) bool) {
	return func(yield func(layeredfs.QualifiedPath) bool) {
		for rel := filepath.Dir(path.Rel); rel != "."; rel = filepath.Dir(rel) {
			if !yield(layeredfs.QualifiedPath{RootID: path.RootID, Rel: rel}) {
				return
			}
		}
	}
}

func isBeneath(path, folder layeredfs.QualifiedPath) bool {
	return path.RootID == folder.RootID && strings.HasPrefix(path.Rel, folder.Rel+string(filepath.Separator))
}

// removesTree reports that an action takes away whatever its target held.
func removesTree(action PlannedActionKind) bool {
	return action == ActionDelete || action == ActionReplaceWithDirectory || action == ActionReplaceDirWithRegular || action == ActionSymlink || action == ActionHardLink
}

func sameOutcome(a, b PlannedChange) bool {
	switch a.Action {
	case ActionWriteRegular, ActionReplaceDirWithRegular:
		return (b.Action == ActionWriteRegular || b.Action == ActionReplaceDirWithRegular) &&
			pickMode(a.Mode, 0o644).Perm() == pickMode(b.Mode, 0o644).Perm() && a.contentSHA256() == b.contentSHA256() && maps.EqualFunc(a.Xattrs, b.Xattrs, bytes.Equal)
	case ActionMkdir, ActionReplaceWithDirectory:
		return (b.Action == ActionMkdir || b.Action == ActionReplaceWithDirectory) &&
			pickMode(a.Mode, 0o755).Perm() == pickMode(b.Mode, 0o755).Perm() && maps.EqualFunc(a.Xattrs, b.Xattrs, bytes.Equal)
	case ActionSymlink:
		return b.Action == ActionSymlink && a.LinkTarget == b.LinkTarget
	case ActionHardLink:
		return b.Action == ActionHardLink && a.HardLinkSource != nil && b.HardLinkSource != nil && *a.HardLinkSource == *b.HardLinkSource
	case ActionDelete, ActionNoop:
		return a.Action == b.Action
	default:
		return false
	}
}

func (change PlannedChange) contentSHA256() string {
	if change.MergedBytes == nil && change.MergedSHA256 != "" {
		return change.MergedSHA256
	}
	return sha256Hex(change.MergedBytes)
}
