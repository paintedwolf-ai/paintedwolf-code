// Package settingsfile reads a settings file where it is used and saves it on
// the content that was read. It keeps no copy.
package settingsfile

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/fseffect"
)

// Mode and DirMode keep device settings and project overlays private to the person.
const (
	Mode    os.FileMode = 0o600
	DirMode os.FileMode = 0o700
)

// ErrChanged reports a save based on content the file no longer has.
var ErrChanged = errors.New("the settings file has changed since it was read")

// UnreadableError reports a file whose settings are not known.
type UnreadableError struct {
	Path string
	Err  error
}

func (e *UnreadableError) Error() string { return fmt.Sprintf("read settings %q: %v", e.Path, e.Err) }
func (e *UnreadableError) Unwrap() error { return e.Err }

// Version identifies the content of a settings file.
type Version string

// Absent is the version of a file that does not exist.
const Absent Version = "absent"

// Content is a settings file as it was read. Value is zero when the file is absent.
type Content[T any] struct {
	Value   T
	Version Version
}

// Exists reports whether the file was there.
func (c Content[T]) Exists() bool { return c.Version != Absent }

// File is one settings file.
type File[T any] struct {
	Path   string
	Decode func([]byte) (T, error)
}

// Read returns the present settings. Any failure other than absence is an *UnreadableError.
func (f File[T]) Read() (Content[T], error) {
	data, err := os.ReadFile(f.Path) // #nosec G304 -- a settings path the host derives
	if errors.Is(err, fs.ErrNotExist) {
		return Content[T]{Version: Absent}, nil
	}
	if err != nil {
		return Content[T]{}, &UnreadableError{Path: f.Path, Err: err}
	}
	value, err := f.Decode(data)
	if err != nil {
		return Content[T]{}, &UnreadableError{Path: f.Path, Err: err}
	}
	return Content[T]{Value: value, Version: versionOf(data)}, nil
}

// Save replaces the file only while it still has the version read, and returns
// the content it left. A nil value removes the file.
func (f File[T]) Save(read Version, value *T) (Content[T], error) {
	if value == nil {
		if read == Absent {
			return Content[T]{Version: Absent}, f.unchanged(read)
		}
		err := fseffect.Remove(fseffect.RemoveRequest{
			Location:     fseffect.PathLocation(f.Path),
			BeforeCommit: func(fseffect.Target) error { return f.unchanged(read) },
		})
		if errors.Is(err, fs.ErrNotExist) {
			err = ErrChanged
		}
		return Content[T]{Version: Absent}, err
	}
	data, err := yaml.Marshal(value)
	if err != nil {
		return Content[T]{}, err
	}
	saved, err := f.Decode(data)
	if err != nil {
		return Content[T]{}, err
	}
	if _, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(f.Path), Source: bytes.NewReader(data), Mode: Mode, DirMode: DirMode,
		BeforeCommit: func(fseffect.Target, fseffect.Result) error { return f.unchanged(read) },
	}); err != nil {
		return Content[T]{}, err
	}
	return Content[T]{Value: saved, Version: versionOf(data)}, nil
}

// Update changes the present settings. A change made meanwhile is read and
// kept: change then runs again on it. A nil result removes the file.
func (f File[T]) Update(change func(Content[T]) (*T, error)) (Content[T], error) {
	for {
		present, err := f.Read()
		if err != nil {
			return Content[T]{}, err
		}
		next, err := change(present)
		if err != nil {
			return Content[T]{}, err
		}
		saved, err := f.Save(present.Version, next)
		if !errors.Is(err, ErrChanged) {
			return saved, err
		}
	}
}

func (f File[T]) unchanged(read Version) error {
	version := Absent
	data, err := os.ReadFile(f.Path) // #nosec G304 -- a settings path the host derives
	if err == nil {
		version = versionOf(data)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if version != read {
		return ErrChanged
	}
	return nil
}

func versionOf(data []byte) Version {
	sum := sha256.Sum256(data)
	return Version(hex.EncodeToString(sum[:]))
}
