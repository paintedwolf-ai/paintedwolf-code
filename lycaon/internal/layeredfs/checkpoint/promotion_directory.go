package checkpoint

import (
	"path/filepath"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// A directory's own stat does not prove that removing its children is reviewed.
// Every live descendant must have its own matching, deleted checkpoint base.
// A deletion that was chosen for a path needs no matching base.
func (l *landingPreview) observeRemovedDirectory(parent layeredfs.QualifiedPath) (map[string]TargetObservation, error) {
	if l.removals == nil {
		l.removals = places[ManifestEntry]{}
		for _, entry := range l.entries {
			// The deletion of an old spelling decides over the change that uses the new one.
			if known, found := l.removals.find(l.plan, entry.Path); !found || !known.Deleted {
				l.removals.set(l.plan, entry.Path, entry)
			}
		}
	}
	root, err := l.pr.targets.openTargetRoot(parent.RootID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	observed := map[string]TargetObservation{}
	var visit func(layeredfs.QualifiedPath) (bool, error)
	visit = func(path layeredfs.QualifiedPath) (bool, error) {
		directory, err := root.Open(path.Rel)
		if err != nil {
			return false, err
		}
		children, err := directory.ReadDir(-1)
		_ = directory.Close()
		if err != nil {
			return false, err
		}
		for _, child := range children {
			childPath := layeredfs.QualifiedPath{RootID: path.RootID, Rel: filepath.Join(path.Rel, child.Name())}
			entry, known := l.removals.find(l.plan, childPath)
			if !known || (!entry.Deleted && entry.Kind != layeredfs.EntryAbsent) {
				return false, nil
			}
			current, err := l.pr.targets.observeTarget(childPath)
			if err != nil {
				return false, err
			}
			if current.Unreadable {
				return false, nil
			}
			chosen := l.choices[entry.Path].Choice == ResolutionApplyWorker
			if !chosen && (!targetMatchesBase(current, entry.Base) || (entry.Base.Mode != 0 && entry.Base.Mode.Perm() != current.Mode.Perm())) {
				return false, nil
			}
			observed[pathKey(childPath)] = current
			if current.Kind == layeredfs.EntryDirectory {
				valid, err := visit(childPath)
				if err != nil || !valid {
					return valid, err
				}
			}
		}
		return true, nil
	}
	valid, err := visit(parent)
	if err != nil {
		return nil, err
	}
	if !valid {
		return nil, nil
	}
	return observed, nil
}
