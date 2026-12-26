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
	Rel    string      `json:"rel"`
	Kind   string      `json:"kind"`
	Mode   os.FileMode `json:"mode,omitempty"`
	SHA256 string      `json:"sha256,omitempty"`
	Size   int64       `json:"size,omitempty"`
	Target string      `json:"target,omitempty"`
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

// keep collects err when removal continues past it and returns it otherwise.
// An entry that is already gone needs no later pass.
func (r TreeRemoval) keep(kept *error, err error) error {
	if err == nil || !r.ContinuePastFailures {
		return err
	}
	if !errors.Is(err, os.ErrNotExist) {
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
