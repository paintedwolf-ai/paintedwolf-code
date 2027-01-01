package fseffect

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/fspath"
)

// EndpointKind is what one side of a file step holds.
type EndpointKind uint8

const (
	EndpointAbsent EndpointKind = iota + 1
	EndpointFile
	EndpointLink
	EndpointFolder
)

// Endpoint is one name and what it holds before or after a file step. SHA256
// covers a file's bytes or a symbolic link's text.
type Endpoint struct {
	Location
	Kind   EndpointKind
	SHA256 string
}

// StepState is how far the disk has come between two endpoints.
type StepState uint8

const (
	// StepUnexpected is every disk this step cannot have left behind.
	StepUnexpected StepState = iota
	StepUntouched
	StepDone
	// StepBothNames means a rename wrote its target as an entry of its own and
	// has not removed the old name yet.
	StepBothNames
	// StepRenamed means the one entry behind both names has its new name and
	// still holds the old content.
	StepRenamed
)

// StepView is one look at the disk for one step.
type StepView struct {
	State StepState
	// OneEntry means both names lead to the same directory entry, as on a disk
	// that ignores case. Removing either name would remove the only copy.
	OneEntry bool
	// Reason says what was found when State is StepUnexpected. It holds an
	// fspath.UnreadError when the disk would not say.
	Reason error
}

// LookAtStep is the only place that judges from the disk how far a step came.
// A name counts as present only when the directory lists exactly that name.
func LookAtStep(before, after Endpoint) StepView {
	oldName, oldErr := cleanLocation(before.Location)
	newName, newErr := cleanLocation(after.Location)
	if err := errors.Join(oldErr, newErr); err != nil {
		return StepView{Reason: err}
	}
	if oldName == newName {
		return lookAtOneName(before, after)
	}
	if before.Kind != after.Kind || before.Kind == EndpointAbsent {
		return StepView{Reason: fmt.Errorf("rename from %s to %s needs the same kind of entry at both names", before.Rel, after.Rel)}
	}
	oldInfo, oldErr := before.lstat()
	newInfo, newErr := after.lstat()
	if err := errors.Join(oldErr, newErr); err != nil {
		return StepView{Reason: err}
	}
	var view StepView
	if oldInfo != nil && newInfo != nil && os.SameFile(oldInfo, newInfo) {
		// Renaming the entry cannot change the spelling of its folder.
		if filepath.Dir(filepath.Join(oldName.Root, oldName.Rel)) != filepath.Dir(filepath.Join(newName.Root, newName.Rel)) {
			return StepView{Reason: fmt.Errorf("%s and %s are the same file in differently named folders", before.Rel, after.Rel)}
		}
		oldListed, oldErr := exactEntryListed(oldName)
		newListed, newErr := exactEntryListed(newName)
		if err := errors.Join(oldErr, newErr); err != nil {
			return StepView{Reason: err}
		}
		if oldListed == newListed {
			return StepView{Reason: fmt.Errorf("%s and %s are the same file under names this step did not create", before.Rel, after.Rel)}
		}
		if oldListed {
			newInfo = nil
		} else {
			oldInfo = nil
		}
		view.OneEntry = true
	}
	switch {
	case newInfo == nil:
		view.State, view.Reason = StepUntouched, before.check(oldInfo)
	case oldInfo != nil:
		view.State, view.Reason = StepBothNames, errors.Join(before.check(oldInfo), after.check(newInfo))
	default:
		view.State, view.Reason = StepDone, after.check(newInfo)
		moved := before
		moved.Location = after.Location
		if view.Reason != nil && view.OneEntry && moved.check(newInfo) == nil {
			view.State, view.Reason = StepRenamed, nil
		}
	}
	if view.Reason != nil {
		view.State = StepUnexpected
	}
	return view
}

func lookAtOneName(before, after Endpoint) StepView {
	info, err := after.lstat()
	if err != nil {
		return StepView{Reason: err}
	}
	afterErr := after.check(info)
	if afterErr == nil {
		return StepView{State: StepDone}
	}
	beforeErr := before.check(info)
	if beforeErr == nil {
		return StepView{State: StepUntouched}
	}
	return StepView{Reason: errors.Join(beforeErr, afterErr)}
}

// Check reports how the disk differs from this endpoint. An fspath.UnreadError
// means that it may not differ at all.
func (e Endpoint) Check() error {
	info, err := e.lstat()
	if err != nil {
		return err
	}
	return e.check(info)
}

// lstat returns nil without an error when nothing is at the name.
func (e Endpoint) lstat() (os.FileInfo, error) {
	loc, err := cleanLocation(e.Location)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(loc.Root)
	if fspath.Gone(err) {
		return nil, nil
	}
	if err != nil {
		return nil, unread(loc, err)
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(loc.Rel)
	if fspath.Gone(err) {
		return nil, nil
	}
	return info, unread(loc, err)
}

// unread marks a read that the system refused. What a refused read would have
// shown is not known, unlike a path that is gone or leads out of its root.
func unread(loc Location, err error) error {
	var refused syscall.Errno
	if !errors.As(err, &refused) || fspath.Gone(err) {
		return err
	}
	return &fspath.UnreadError{Path: filepath.Join(loc.Root, loc.Rel), Cause: err}
}

func (e Endpoint) check(info os.FileInfo) error {
	if e.Kind == EndpointAbsent {
		if info != nil {
			return fmt.Errorf("%s: %w", e.Rel, os.ErrExist)
		}
		return nil
	}
	if info == nil {
		return fmt.Errorf("%s: %w", e.Rel, os.ErrNotExist)
	}
	var digest string
	var err error
	switch {
	case e.Kind == EndpointFolder && info.IsDir():
		return nil
	case e.Kind == EndpointFile && info.Mode().IsRegular():
		digest, err = e.fileDigest(info)
	case e.Kind == EndpointLink && info.Mode()&os.ModeSymlink != 0:
		digest, err = e.linkDigest()
	default:
		return fmt.Errorf("%s holds another kind of entry", e.Rel)
	}
	if err != nil {
		return err
	}
	if digest != e.SHA256 {
		return fmt.Errorf("%s holds other content", e.Rel)
	}
	return nil
}

func (e Endpoint) fileDigest(observed os.FileInfo) (string, error) {
	file, err := OpenRead(e.Location)
	if err != nil {
		return "", unread(e.Location, err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !os.SameFile(observed, info) {
		return "", ErrPredicateChanged
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", unread(e.Location, err)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (e Endpoint) linkDigest() (string, error) {
	root, err := os.OpenRoot(e.Root)
	if err != nil {
		return "", unread(e.Location, err)
	}
	defer func() { _ = root.Close() }()
	text, err := root.Readlink(e.Rel)
	if err != nil {
		return "", unread(e.Location, err)
	}
	digest := sha256.Sum256([]byte(text))
	return hex.EncodeToString(digest[:]), nil
}

// exactEntryListed compares every part of the path with the names its folders
// list, because a lookup on a disk that ignores case also finds other spellings.
func exactEntryListed(loc Location) (bool, error) {
	root, err := os.OpenRoot(loc.Root)
	if err != nil {
		return false, unread(loc, err)
	}
	defer func() { _ = root.Close() }()
	folder := "."
	for _, name := range strings.Split(loc.Rel, string(filepath.Separator)) {
		dir, err := root.Open(folder)
		if err != nil {
			return false, unread(loc, err)
		}
		names, err := dir.Readdirnames(-1)
		if err := errors.Join(err, dir.Close()); err != nil {
			return false, unread(loc, err)
		}
		if !slices.Contains(names, name) {
			return false, nil
		}
		folder = filepath.Join(folder, name)
	}
	return true, nil
}
