package checkpoint

import (
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// keptChanges is what the choices keep as it is in the project.
type keptChanges struct {
	// at names the path that a place is kept by.
	at places[layeredfs.QualifiedPath]
	// holds are the folders that cannot go, each with a path in it that is kept or gets content.
	holds places[layeredfs.QualifiedPath]
	// left are the entries that stay out without a choice of their own, and unchosen lists them.
	left     map[layeredfs.QualifiedPath]bool
	unchosen []layeredfs.QualifiedPath
}

// keep works out what stays: each kept path, what is in a folder that is kept although the result
// takes it away, and each folder that would go with something that stays in it.
func (l *landingPreview) keep() error {
	l.kept = keptChanges{at: places[layeredfs.QualifiedPath]{}, holds: places[layeredfs.QualifiedPath]{}, left: map[layeredfs.QualifiedPath]bool{}}
	order := func(a, b layeredfs.QualifiedPath) int { return strings.Compare(pathKey(a), pathKey(b)) }
	for _, path := range slices.SortedFunc(maps.Keys(l.choices), order) {
		choice := l.choices[path].Choice
		if choice == ResolutionApplyWorker {
			continue
		}
		if err := l.hold(path, choice == ResolutionKeepTarget); err != nil {
			return err
		}
	}
	if len(l.kept.at) == 0 && len(l.kept.holds) == 0 {
		return nil
	}
	folders := places[bool]{}
	for _, entry := range l.entries {
		if l.choices[entry.Path].Choice != ResolutionKeepTarget {
			continue
		}
		takes, err := l.takesFolder(entry)
		if err != nil {
			return err
		}
		if takes {
			folders.set(l.plan, entry.Path, true)
		}
	}
	for _, entry := range l.entries {
		for folder := range l.plan.foldersAbove(entry.Path) {
			if _, kept := folders.find(l.plan, folder); kept {
				if err := l.leave(entry); err != nil {
					return err
				}
				break
			}
		}
	}
	// What is kept with its other spelling can hold a folder that was looked at before.
	for settled := false; !settled; {
		before := len(l.kept.unchosen)
		if err := l.leaveHeldFolders(); err != nil {
			return err
		}
		settled = len(l.kept.unchosen) == before
	}
	return nil
}

// leaveHeldFolders keeps each folder that would go with something that stays in it.
func (l *landingPreview) leaveHeldFolders() error {
	for _, entry := range l.entries {
		if !takesBaseFolder(entry) {
			continue
		}
		place, err := l.project.now.resolve(entry.Path)
		if err != nil {
			return err
		}
		if _, holds := l.kept.holds.find(l.plan, place); holds {
			if err := l.leave(entry); err != nil {
				return err
			}
		}
	}
	return nil
}

// hold keeps the folders around path, and path itself if it is kept.
func (l *landingPreview) hold(path layeredfs.QualifiedPath, kept bool) error {
	place, err := l.project.now.resolve(path)
	if errors.Is(err, layeredfs.ErrInvalidRoot) {
		// Nothing lands outside the target roots.
		return nil
	}
	if err != nil {
		return err
	}
	if kept {
		l.kept.at.set(l.plan, place, path)
	}
	for folder := range l.plan.foldersAbove(place) {
		l.kept.holds.set(l.plan, folder, path)
	}
	return nil
}

// leave keeps an entry that has no choice of its own, with its other spelling.
func (l *landingPreview) leave(entry ManifestEntry) error {
	pair := []layeredfs.QualifiedPath{entry.Path}
	if now, renamed := l.renamed[entry.Path]; renamed {
		pair = append(pair, now)
	} else if origin, respelled := l.origins[entry.Path]; respelled {
		pair = append(pair, origin.Path)
	}
	for _, path := range pair {
		if _, chosen := l.choices[path]; chosen {
			return nil
		}
	}
	for _, path := range pair {
		if l.kept.left[path] {
			continue
		}
		l.kept.left[path] = true
		l.kept.unchosen = append(l.kept.unchosen, path)
		if err := l.hold(path, true); err != nil {
			return err
		}
	}
	return nil
}

// chosenAbsent finds a folder above place that a choice keeps out of the project.
func (l *landingPreview) chosenAbsent(place layeredfs.QualifiedPath) (folder layeredfs.QualifiedPath, found bool, err error) {
	for folder := range l.plan.foldersAbove(place) {
		kept, isKept := l.kept.at.find(l.plan, folder)
		if !isKept || l.choices[kept].Choice != ResolutionKeepTarget {
			continue
		}
		if cur, err := l.project.observe(kept); err != nil || cur.Kind == layeredfs.EntryAbsent {
			return kept, err == nil, err
		}
	}
	return place, false, nil
}

// takesBaseFolder reports that an entry leaves nothing of a folder that was there.
func takesBaseFolder(entry ManifestEntry) bool {
	return entry.Base.Kind == layeredfs.EntryDirectory &&
		(entry.Deleted || entry.Kind != layeredfs.EntryDirectory || entry.DirectoryReplaced)
}

// takesFolder reports that what is in the folder at an entry can change only with the entry: the
// worker's folder is gone, or the project has none there.
func (l *landingPreview) takesFolder(entry ManifestEntry) (bool, error) {
	if takesBaseFolder(entry) || takesBaseFolder(l.origins[entry.Path]) {
		return true, nil
	}
	if entry.Deleted || entry.Kind != layeredfs.EntryDirectory {
		return false, nil
	}
	cur, err := l.project.observe(entry.Path)
	return cur.Kind != layeredfs.EntryDirectory, err
}
