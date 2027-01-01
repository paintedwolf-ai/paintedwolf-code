package sourcerewind

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func location(root, path string) (fseffect.Location, error) {
	rel := filepath.FromSlash(path)
	if root == "" || !filepath.IsAbs(root) || !filepath.IsLocal(rel) || rel == "." || strings.Contains(path, "\\") {
		return fseffect.Location{}, fmt.Errorf("invalid rewind location")
	}
	return fseffect.Location{Root: root, Rel: rel}, nil
}

func endpoint(root string, v sourceledger.RestorableVersion) fseffect.Endpoint {
	e := fseffect.Endpoint{Location: fseffect.Location{Root: root, Rel: filepath.FromSlash(v.Path)}, SHA256: v.SHA256}
	switch v.State {
	case api.SourceVersionStateAbsent:
		e.Kind = fseffect.EndpointAbsent
	case api.SourceVersionStateContent:
		e.Kind = fseffect.EndpointFile
	case api.SourceVersionStateLink:
		e.Kind = fseffect.EndpointLink
	case api.SourceVersionStateDirectory, api.SourceVersionStateUnresolved:
		// The zero kind matches nothing on disk.
	}
	return e
}

// step is one file on its way between two recorded versions.
type step struct {
	file          File
	before, after sourceledger.RestorableVersion
}

func (f File) step(reverse bool) step {
	if reverse {
		return step{file: f, before: f.Target, after: f.Expected}
	}
	return step{file: f, before: f.Expected, after: f.Target}
}

// look counts the recorded folders at the file's name as the file's absence.
func (s step) look() fseffect.StepView {
	if len(s.file.Folders) > 0 && s.file.folderAt(s.after.Path) {
		if s.before.State == api.SourceVersionStateAbsent {
			return fseffect.StepView{State: fseffect.StepUntouched}
		}
		return fseffect.StepView{State: fseffect.StepDone}
	}
	if s.before.Path == s.after.Path && s.file.fileAbove(s.after.Path) != "" {
		afterErr := s.file.check(s.after)
		if afterErr == nil {
			return fseffect.StepView{State: fseffect.StepDone}
		}
		if s.before.State == api.SourceVersionStateAbsent {
			return fseffect.StepView{State: fseffect.StepUntouched}
		}
		return fseffect.StepView{Reason: afterErr}
	}
	return fseffect.LookAtStep(endpoint(s.file.RootPath, s.before), endpoint(s.file.RootPath, s.after))
}

// require fails unless the disk is exactly in the wanted state.
func (s step) require(want fseffect.StepState) error {
	view := s.look()
	if view.State == want {
		return nil
	}
	return s.unexpected(view)
}

func (s step) unexpected(view fseffect.StepView) error {
	return errors.Join(fmt.Errorf("rewind stopped: the files on disk do not match the step from %s to %s", s.before.Path, s.after.Path), view.Reason)
}

// Tests stop or interfere between two writes of one step, inside a removal,
// and in a rename whose folder cannot be flushed.
var (
	testHookBetweenWrites      func()
	testHookBeforeRemoveCommit func() error
	testHookBeforeRename       func()
	testHookAfterRename        func() error
)

func betweenWrites() {
	if testHookBetweenWrites != nil {
		testHookBetweenWrites()
	}
}

// run carries the step out, starting at the state the caller decided on. A step
// that starts half done never reports NotCommitted: its earlier write remains.
func (s step) run(from fseffect.StepState) (fseffect.PublicationState, error) {
	view := s.look()
	var pub fseffect.PublicationState
	var err error
	switch {
	case view.State != from:
		pub, err = fseffect.PublicationNotCommitted, s.unexpected(view)
	case from == fseffect.StepUntouched:
		return s.start(view.OneEntry)
	case from == fseffect.StepBothNames:
		pub, err = s.remove(s.before, endpoint(s.file.RootPath, s.after).Check)
	case from == fseffect.StepRenamed:
		pub, err = s.writeRenamed()
	default:
		pub, err = fseffect.PublicationNotCommitted, s.unexpected(view)
	}
	if err != nil && !pub.Committed() && from != fseffect.StepUntouched {
		pub = fseffect.PublicationUnknown
	}
	return pub, err
}

func (s step) start(oneEntry bool) (fseffect.PublicationState, error) {
	switch {
	case s.after.State == api.SourceVersionStateAbsent:
		return s.remove(s.before, nil)
	case s.before.Path == s.after.Path:
		return s.replace(s.before)
	case oneEntry:
		return s.renameThenWrite()
	default:
		return s.writeThenRemove()
	}
}

// takeBack undoes the first write of a step that stopped half way.
func (s step) takeBack(from fseffect.StepState) error {
	switch from {
	case fseffect.StepBothNames:
		_, err := s.remove(s.after, endpoint(s.file.RootPath, s.before).Check)
		return err
	case fseffect.StepRenamed:
		_, err := s.rename(s.renamed(), s.before.Path)
		return err
	default:
		return nil
	}
}

// writeThenRemove publishes the target only while absent, so an external file
// there is never adopted, then removes the old name.
func (s step) writeThenRemove() (fseffect.PublicationState, error) {
	absent := s.after
	absent.State, absent.SHA256, absent.Content = api.SourceVersionStateAbsent, "", nil
	pub, err := s.replace(absent)
	if err == nil {
		betweenWrites()
		pub, err = s.remove(s.before, endpoint(s.file.RootPath, s.after).Check)
		if err == nil || pub.Committed() {
			return pub, err
		}
	} else if !pub.Committed() {
		return pub, err
	}
	if pub == fseffect.PublicationUnknown {
		// The old file may be held under a removal name, so the new one stays.
		return pub, s.diverged(err)
	}
	if _, undoErr := s.remove(s.after, s.oldNameExists); undoErr != nil {
		return fseffect.PublicationUnknown, s.diverged(errors.Join(err, undoErr))
	}
	return fseffect.PublicationNotCommitted, err
}

// renameThenWrite serves a disk on which both names are one entry. The step is
// committed only once that entry also holds the new content.
func (s step) renameThenWrite() (fseffect.PublicationState, error) {
	pub, err := s.rename(s.before, s.after.Path)
	if !pub.Committed() || s.before.SHA256 == s.after.SHA256 {
		return pub, err
	}
	if err == nil {
		betweenWrites()
		pub, err = s.writeRenamed()
		if err == nil || pub.Committed() {
			return pub, err
		}
	}
	if _, undoErr := s.rename(s.renamed(), s.before.Path); undoErr != nil {
		return fseffect.PublicationUnknown, s.diverged(errors.Join(err, undoErr))
	}
	return fseffect.PublicationNotCommitted, err
}

func (s step) writeRenamed() (fseffect.PublicationState, error) {
	return s.replace(s.renamed())
}

// renamed is the old version under its new name.
func (s step) renamed() sourceledger.RestorableVersion {
	v := s.before
	v.Path = s.after.Path
	return v
}

func (s step) diverged(err error) error {
	return fmt.Errorf("rewind rename diverged between %s and %s: %w", s.before.Path, s.after.Path, err)
}

func (s step) oldNameExists() error {
	_, err := os.Lstat(filepath.Join(s.file.RootPath, filepath.FromSlash(s.before.Path)))
	return err
}

// rename moves the entry only while it holds from's content. The entry itself
// is compared once more next to the rename. No system call renames on condition
// of content, so a save into the same file after the check is moved along with
// it; its content is kept under the other name.
func (s step) rename(from sourceledger.RestorableVersion, to string) (fseffect.PublicationState, error) {
	source := endpoint(s.file.RootPath, from)
	identity, err := fspath.EntryIdentity(filepath.Join(source.Root, source.Rel))
	if err == nil {
		err = source.Check()
	}
	if err != nil {
		return fseffect.PublicationNotCommitted, s.unexpected(fseffect.StepView{Reason: err})
	}
	if testHookBeforeRename != nil {
		testHookBeforeRename()
	}
	err = fseffect.ReplaceByRelocateGuarded(source.Location, fseffect.Location{Root: source.Root, Rel: filepath.FromSlash(to)}, identity)
	if err == nil && testHookAfterRename != nil {
		err = testHookAfterRename()
	}
	var published *fseffect.PublicationError
	if errors.As(err, &published) {
		return published.Publication, err
	}
	if err != nil {
		return fseffect.PublicationNotCommitted, err
	}
	return fseffect.PublicationDurable, nil
}

// remove deletes v only while it holds its recorded content. In a rename,
// otherCopy confirms the remaining name while v is already moved aside, so the
// last copy of a file cannot be removed.
func (s step) remove(v sourceledger.RestorableVersion, otherCopy func() error) (fseffect.PublicationState, error) {
	loc, err := location(s.file.RootPath, v.Path)
	if err != nil {
		return fseffect.PublicationNotCommitted, err
	}
	req := fseffect.RemoveRequest{Kind: fseffect.RemoveFile, Location: loc}
	if v.State == api.SourceVersionStateLink {
		// fseffect compares the text of a link itself.
		req.Kind, req.LinkSHA256 = fseffect.RemoveLink, v.SHA256
	}
	req.BeforeCommit = func(target fseffect.Target) error {
		if testHookBeforeRemoveCommit != nil {
			if hookErr := testHookBeforeRemoveCommit(); hookErr != nil {
				return hookErr
			}
		}
		if req.Kind == fseffect.RemoveFile {
			if err := holdsContent(target, v); err != nil {
				return err
			}
		}
		if otherCopy != nil {
			return otherCopy()
		}
		return nil
	}
	return fseffect.Remove(req)
}

// holdsContent reads through the descriptor held by fseffect, which confines
// the last check and the unlink to one folder.
func holdsContent(target fseffect.Target, v sourceledger.RestorableVersion) error {
	file, err := target.Open()
	if err != nil {
		return err
	}
	raw, readErr := io.ReadAll(io.LimitReader(file, int64(len(v.Content))+1))
	_ = file.Close()
	if readErr != nil {
		return readErr
	}
	if textfile.SHA256(raw) != v.SHA256 {
		return fmt.Errorf("rewind file changed: %s", v.Path)
	}
	return nil
}

// replace writes the new version at its name while that name still holds current.
func (s step) replace(current sourceledger.RestorableVersion) (fseffect.PublicationState, error) {
	root, after := s.file.RootPath, s.after
	loc, err := location(root, after.Path)
	if err != nil {
		return fseffect.PublicationNotCommitted, err
	}
	if textfile.SHA256(after.Content) != after.SHA256 {
		return fseffect.PublicationNotCommitted, fmt.Errorf("rewind retained content failed integrity verification")
	}
	occupied := current.State != api.SourceVersionStateAbsent
	if after.State == api.SourceVersionStateLink {
		allowedRoots := s.file.AllowedRoots
		if len(allowedRoots) == 0 {
			allowedRoots = []string{root}
		}
		if err := projectpaths.AdmitLinkTargetRoots(filepath.Join(root, filepath.FromSlash(after.Path)), string(after.Content), allowedRoots); err != nil {
			return fseffect.PublicationNotCommitted, err
		}
		return fseffect.Link(fseffect.LinkRequest{Location: loc, Target: string(after.Content), Replace: occupied, BeforeCommit: func(fseffect.Target) error {
			return endpoint(root, current).Check()
		}})
	}
	res, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location:     loc,
		Source:       bytes.NewReader(after.Content),
		Mode:         os.FileMode(s.file.Mode),
		DirMode:      0o755,
		NoReplace:    !occupied,
		BeforeCommit: func(fseffect.Target, fseffect.Result) error { return endpoint(root, current).Check() },
	})
	var published *fseffect.PublicationError
	if errors.As(err, &published) {
		return published.Publication, err
	}
	return res.Publication, err
}
