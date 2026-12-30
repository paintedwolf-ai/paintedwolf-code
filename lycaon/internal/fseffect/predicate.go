package fseffect

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"os"
)

// ErrPredicateChanged refuses a metadata/access observation whose exact target
// changed during the probe. It is not a boolean false or a reusable grant.
var ErrPredicateChanged = errors.New("filesystem predicate target changed")

// RequireTargetContent returns a precondition that verifies target is still a
// regular file whose exact bytes match expected, returning ErrPredicateChanged
// if another writer created, modified, or removed it.
func RequireTargetContent(expected []byte) func(Target) error {
	wantSum := sha256.Sum256(expected)
	wantSize := int64(len(expected))
	return func(target Target) error {
		info, err := target.Lstat()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return ErrPredicateChanged
			}
			return err
		}
		if !info.Mode().IsRegular() || info.Size() != wantSize {
			return ErrPredicateChanged
		}
		f, err := target.Open()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return ErrPredicateChanged
			}
			return err
		}
		defer func() { _ = f.Close() }()
		opened, err := f.Stat()
		if err != nil || !os.SameFile(info, opened) {
			return ErrPredicateChanged
		}
		h := sha256.New()
		n, err := io.Copy(h, f)
		if err != nil {
			return err
		}
		if n != wantSize || !bytes.Equal(h.Sum(nil), wantSum[:]) {
			return ErrPredicateChanged
		}
		return nil
	}
}
