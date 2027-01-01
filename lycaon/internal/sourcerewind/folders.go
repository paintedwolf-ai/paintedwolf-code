package sourcerewind

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/pkg/api"
)

// Folder is a folder that stands at a file's name, or below it, while the file
// is not there.
type Folder struct {
	Path string `json:"path"`
	Mode uint32 `json:"mode"`
}

const newFolderMode = 0o755

// arrangeFolders orders the steps so that a file and the folder which holds
// other files of this rewind can change places, and returns what else stands in
// the way.
func (o *Operation) arrangeFolders() ([]sourceledger.RewindIssue, error) {
	rank := func(f File) int {
		switch {
		case f.Target.State == api.SourceVersionStateAbsent:
			return 0
		case f.replacesFolder():
			return 2
		default:
			return 1
		}
	}
	slices.SortStableFunc(o.Files, func(a, b File) int { return rank(a) - rank(b) })
	issues := []sourceledger.RewindIssue{}
	for i := range o.Files {
		f := &o.Files[i]
		occupied := func(at string) {
			issues = append(issues, sourceledger.RewindIssue{RootID: f.Target.RootID, Path: at, Code: "destination_occupied"})
		}
		switch {
		case f.replacesFolder():
			blocker, err := o.listFolders(i)
			if err != nil {
				return nil, err
			}
			if blocker != "" {
				occupied(blocker)
			}
		case f.Target.State == api.SourceVersionStateAbsent:
			f.Folders = o.foldersToCome(i)
		case f.Expected.State == api.SourceVersionStateAbsent || f.Expected.Path != f.Target.Path:
			if blocker := f.fileAbove(f.Target.Path); blocker != "" && !slices.ContainsFunc(o.Files[:i], func(above File) bool {
				return above.RootPath == f.RootPath && above.Expected.Path == blocker && above.Target.State == api.SourceVersionStateAbsent
			}) {
				occupied(blocker)
			}
		}
	}
	return issues, nil
}

// replacesFolder reports a folder where the file is to come back.
func (f File) replacesFolder() bool {
	return f.Expected.State == api.SourceVersionStateAbsent && f.folderAt(f.Target.Path)
}

func (f File) folderAt(at string) bool {
	info, err := os.Lstat(f.abs(at))
	return err == nil && info.IsDir() && f.fileAbove(at) == ""
}

func (f File) abs(at string) string {
	return filepath.Join(f.RootPath, filepath.FromSlash(at))
}

// fileAbove names the file or link that stands where at needs a folder. A link
// counts as such an entry: what it leads to is not below the name.
func (f File) fileAbove(at string) string {
	for i, c := range at {
		if c != '/' {
			continue
		}
		info, err := os.Lstat(f.abs(at[:i]))
		if err != nil {
			return ""
		}
		if !info.IsDir() {
			return at[:i]
		}
	}
	return ""
}

// check reports how the disk differs from a version.
func (f File) check(v sourceledger.RestorableVersion) error {
	above := f.fileAbove(v.Path)
	switch {
	case above == "":
		return endpoint(f.RootPath, v).Check()
	case v.State == api.SourceVersionStateAbsent:
		return nil
	default:
		return fmt.Errorf("%s is not a folder that holds %s", above, v.Path)
	}
}

func below(folder, name string) bool { return strings.HasPrefix(name, folder+"/") }

// leavers are the versions that earlier steps take out of the folder at the
// file's name.
func (o *Operation) leavers(index int, reverse bool) map[string]sourceledger.RestorableVersion {
	f := o.Files[index]
	found := map[string]sourceledger.RestorableVersion{}
	for i, other := range o.Files {
		s := other.step(reverse)
		if i != index && other.RootPath == f.RootPath && s.before.State != api.SourceVersionStateAbsent &&
			below(f.Target.Path, s.before.Path) && (s.after.State == api.SourceVersionStateAbsent || !below(f.Target.Path, s.after.Path)) {
			found[s.before.Path] = s.before
		}
	}
	return found
}

// listFolders records the folders at the file's name and returns the first
// entry in them that no earlier step of this rewind takes away.
func (o *Operation) listFolders(index int) (string, error) {
	f := &o.Files[index]
	leaving := o.leavers(index, false)
	f.Folders = nil
	blocker := ""
	err := filepath.WalkDir(f.abs(f.Target.Path), func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(f.RootPath, name)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !entry.IsDir() {
			if _, planned := leaving[rel]; planned {
				return nil
			}
			blocker = rel
			return filepath.SkipAll
		}
		holdsLeaver := false
		for leaver := range leaving {
			holdsLeaver = holdsLeaver || below(rel, leaver)
		}
		if !holdsLeaver {
			blocker = rel
			return filepath.SkipAll
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		f.Folders = append(f.Folders, Folder{Path: rel, Mode: uint32(info.Mode().Perm())})
		return nil
	})
	return blocker, err
}

// foldersToCome lists the folders that later steps need at the file's name.
func (o *Operation) foldersToCome(index int) []Folder {
	f := o.Files[index]
	names := map[string]bool{}
	for _, other := range o.Files {
		if other.RootPath != f.RootPath || other.Target.State == api.SourceVersionStateAbsent || !below(f.Expected.Path, other.Target.Path) {
			continue
		}
		for folder := path.Dir(other.Target.Path); folder == f.Expected.Path || below(f.Expected.Path, folder); folder = path.Dir(folder) {
			names[folder] = true
		}
	}
	var folders []Folder
	for name := range names {
		folders = append(folders, Folder{Path: name, Mode: newFolderMode})
	}
	slices.SortFunc(folders, func(a, b Folder) int { return strings.Compare(a.Path, b.Path) })
	return folders
}

// checkFolders refuses before the first step when the folder gained an entry.
func (o *Operation) checkFolders(index int) error {
	f := o.Files[index]
	if !f.replacesFolder() {
		return nil
	}
	blocker, err := o.listFolders(index)
	o.Files[index].Folders = f.Folders
	if err != nil {
		return err
	}
	if blocker != "" {
		return &sourceledger.RewindBlockedError{Issues: []sourceledger.RewindIssue{{RootID: f.Target.RootID, Path: blocker, Code: "destination_occupied"}}}
	}
	return nil
}

// clearFolders removes the recorded folders once the earlier steps have emptied
// them. Any other entry keeps its folder and fails the step.
func (o *Operation) clearFolders(index int, reverse bool) error {
	f := o.Files[index]
	s := f.step(reverse)
	if len(f.Folders) == 0 || s.before.State != api.SourceVersionStateAbsent || !f.folderAt(f.Target.Path) {
		return nil
	}
	if err := o.clearHeld(index, reverse); err != nil {
		return err
	}
	entries := map[string]fseffect.TreeEntry{}
	for _, folder := range f.Folders {
		info, err := os.Lstat(f.abs(folder.Path))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(filepath.FromSlash(f.Target.Path), filepath.FromSlash(folder.Path))
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		entries[rel] = fseffect.TreeEntry{Rel: rel, Kind: "dir", Mode: info.Mode().Perm()}
	}
	identity, err := fspath.EntryIdentity(f.abs(f.Target.Path))
	if err != nil {
		return err
	}
	loc, err := location(f.RootPath, f.Target.Path)
	if err != nil {
		return err
	}
	return fseffect.TreeRemoval{Entries: entries}.Remove(loc, identity)
}

// clearHeld finishes removals that stopped after moving a file aside, when the
// entry still holds exactly what the earlier step was removing.
func (o *Operation) clearHeld(index int, reverse bool) error {
	f := o.Files[index]
	leaving := o.leavers(index, reverse)
	for _, folder := range f.Folders {
		entries, err := os.ReadDir(f.abs(folder.Path))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), fseffect.RemovalNamePrefix) {
				continue
			}
			for name, held := range leaving {
				if path.Dir(name) != folder.Path {
					continue
				}
				held.Path = path.Join(folder.Path, entry.Name())
				if endpoint(f.RootPath, held).Check() != nil {
					continue
				}
				if _, err := f.step(reverse).remove(held, nil); err != nil {
					return err
				}
				break
			}
		}
	}
	return nil
}

// ensureFolders makes the recorded folders that are missing in a state in which
// the file is absent.
func (f File) ensureFolders(at sourceledger.RestorableVersion) error {
	if at.State != api.SourceVersionStateAbsent {
		return nil
	}
	for _, folder := range f.Folders {
		if f.folderAt(folder.Path) {
			continue
		}
		loc, err := location(f.RootPath, folder.Path)
		if err != nil {
			return err
		}
		if _, err := fseffect.MkdirAll(loc, newFolderMode); err != nil {
			return err
		}
		// Setting the mode also clears a group bit inherited from the parent.
		if info, err := os.Lstat(f.abs(folder.Path)); err == nil && uint32(info.Mode().Perm()) == folder.Mode {
			continue
		}
		identity, err := fspath.EntryIdentity(f.abs(folder.Path))
		if err != nil {
			return err
		}
		if err := fseffect.RestoreDirectoryMode(loc, identity, os.FileMode(folder.Mode)); err != nil {
			return err
		}
	}
	return nil
}
