package fseffect

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
)

// TreeEntry is one planned entry in a tree snapshot, in deterministic copy order.
type TreeEntry struct {
	Rel    string      `json:"-"`
	Kind   string      `json:"kind"`
	Mode   os.FileMode `json:"mode,omitempty"`
	SHA256 string      `json:"sha256,omitempty"`
	Size   int64       `json:"size,omitempty"`
	Target string      `json:"-"`
}

// TreeRemoval deletes a tree through held directories without following links.
type TreeRemoval struct {
	// ContinuePastFailures removes every entry it can and reports the rest,
	// for storage that a later pass finishes.
	ContinuePastFailures bool
	// Entries, when supplied, permits only the listed descendants and content.
	Entries map[string]TreeEntry
	Nonce   string
	// BeforeFirstUnlink runs after the first entry is verified, while it can
	// still be restored. A failure stops removal with the tree intact.
	BeforeFirstUnlink func() error
	// VerifyBeforeUnlink, when supplied alongside Entries, runs for each entry
	// (files, symlinks, and directories) after it is verified (and quarantined
	// for leaves) and before it is unlinked.
	VerifyBeforeUnlink func(rel string, entry TreeEntry) error
}

func (r *TreeRemoval) beforeUnlink() error {
	if r.BeforeFirstUnlink == nil {
		return nil
	}
	if err := r.BeforeFirstUnlink(); err != nil {
		return err
	}
	r.BeforeFirstUnlink = nil
	return nil
}

// RemoveTreeGuarded deletes a tree that is still expected and stops at the
// first failure.
func RemoveTreeGuarded(loc Location, expected string) error {
	return TreeRemoval{}.Remove(loc, expected)
}

// Once the root is open, a missing name can belong to a descendant or
// another tree checked before unlinking. Only the initial root lookup can
// report the whole tree absent. Preserve independent cleanup failures.
func treeWalkError(err error) error {
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var failures []error
		for _, cause := range joined.Unwrap() {
			failures = append(failures, treeWalkError(cause))
		}
		return errors.Join(failures...)
	}
	return errors.New("missing entry during tree removal: " + err.Error())
}

// keep collects err when removal continues past it and returns it otherwise.
// An entry that is already gone needs no later pass.
func (r TreeRemoval) keep(kept *error, err error) error {
	if err == nil || !r.ContinuePastFailures {
		return err
	}
	if !os.IsNotExist(err) {
		*kept = errors.Join(*kept, err)
	}
	return nil
}

func (r TreeRemoval) permitsDirectory(rel string) bool {
	return r.Entries == nil || r.Entries[rel].Kind == "dir"
}

func (entry TreeEntry) verifyFile(target Target) error {
	info, err := target.Lstat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != entry.Size || info.Mode().Perm() != entry.Mode {
		return ErrPostcondition
	}
	f, err := target.Open()
	if err != nil {
		return err
	}
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return errors.Join(ErrPostcondition, err, f.Close())
	}
	h := sha256.New()
	n, readErr := io.Copy(h, f)
	if err := errors.Join(readErr, f.Close()); err != nil {
		return err
	}
	if n != entry.Size || hex.EncodeToString(h.Sum(nil)) != entry.SHA256 {
		return ErrPostcondition
	}
	return nil
}

// RemovalPath lets recovery identify an interrupted conditional unlink without
// extending the original basename or claiming an unrelated temporary file.
func (entry TreeEntry) RemovalPath(nonce string) string {
	sum := sha256.Sum256([]byte(nonce + "\x00" + entry.Rel))
	return path.Join(path.Dir(entry.Rel), ".paintedwolf-remove-"+hex.EncodeToString(sum[:16]))
}
