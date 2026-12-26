package worker

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/sourceblob"
)

type promotionRead uint8

const (
	entryKind promotionRead = iota
	entryBody
	ledgerBody
)

// A missing file and an empty one are distinct. The version comes from
// the bytes used for the plan, never from another read after planning.
type promotionVersion struct {
	exists bool
	mode   os.FileMode
	digest string
}

func readPromotionInput(promote PromoteRoots, id promoteIdentity) ([]byte, promotionVersion, error) {
	dir, err := branchAbsFor(promote, id.RootID, ".")
	if err != nil {
		return nil, promotionVersion{}, err
	}
	return readPromotionEntry(dir, id.ScopeRel, entryBody)
}

var errPromotionParentLink = errors.New("link above promotion path")

// Each ancestor must be a real directory. A link is an entry in its own
// right, never the contents of its destination.
func readPromotionEntry(dir, rel string, purpose promotionRead) ([]byte, promotionVersion, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, promotionVersion{}, err
	}
	if !info.IsDir() {
		return nil, promotionVersion{}, fmt.Errorf("promotion root unavailable: %s", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, promotionVersion{}, err
	}
	defer func(r *os.Root) { _ = r.Close() }(root)
	current, err := root.Stat(".")
	if err != nil {
		return nil, promotionVersion{}, err
	}
	if !os.SameFile(info, current) {
		return nil, promotionVersion{}, fmt.Errorf("promotion root changed: %s", dir)
	}
	if !filepath.IsLocal(rel) {
		return nil, promotionVersion{}, fmt.Errorf("invalid promotion path %q", rel)
	}
	name := filepath.FromSlash(filepath.Clean(rel))
	for {
		part, rest, found := strings.Cut(name, string(filepath.Separator))
		if !found {
			break
		}
		info, err := root.Lstat(part)
		if errors.Is(err, os.ErrNotExist) {
			return nil, promotionVersion{}, nil
		}
		if err != nil {
			return nil, promotionVersion{}, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, promotionVersion{}, &os.PathError{Op: "lstat", Path: filepath.Join(dir, rel), Err: errPromotionParentLink}
		}
		if !info.IsDir() {
			return nil, promotionVersion{}, nil
		}
		child, err := root.OpenRoot(part)
		if err != nil {
			return nil, promotionVersion{}, err
		}
		defer func() { _ = child.Close() }()
		held, err := child.Stat(".")
		if err != nil {
			return nil, promotionVersion{}, err
		}
		if !os.SameFile(held, info) {
			return nil, promotionVersion{}, fmt.Errorf("parent changed for %q", rel)
		}
		root = child
		name = rest
	}
	entry, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, promotionVersion{}, nil
	}
	if err != nil {
		return nil, promotionVersion{}, err
	}
	version := promotionVersion{exists: true, mode: entry.Mode()}
	if purpose == entryKind {
		return nil, version, nil
	}
	if entry.Mode()&os.ModeSymlink != 0 {
		target, err := root.Readlink(name)
		version.digest = contentSHA256([]byte(target))
		return []byte(target), version, err
	}
	if entry.IsDir() {
		return nil, version, nil
	}
	if !entry.Mode().IsRegular() {
		return nil, promotionVersion{}, fmt.Errorf("unsupported promotion path %q", name)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, promotionVersion{}, err
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil {
		return nil, promotionVersion{}, err
	}
	if !os.SameFile(entry, opened) {
		return nil, promotionVersion{}, fmt.Errorf("promotion file changed: %s", name)
	}
	var body []byte
	var count int64
	if purpose == ledgerBody && opened.Size() > sourceblob.MaxRevisionContentBytes {
		hash := sha256.New()
		count, err = io.Copy(hash, f)
		version.digest = hex.EncodeToString(hash.Sum(nil))
	} else {
		body, err = io.ReadAll(f)
		count = int64(len(body))
		version.digest = contentSHA256(body)
	}
	if err != nil {
		return nil, promotionVersion{}, err
	}
	after, err := f.Stat()
	if err != nil {
		return nil, promotionVersion{}, err
	}
	if after.Size() != count || opened.Size() != after.Size() || !after.ModTime().Equal(opened.ModTime()) || after.Mode() != opened.Mode() {
		return nil, promotionVersion{}, fmt.Errorf("promotion file changed: %s", name)
	}
	version.mode = opened.Mode()
	return body, version, nil
}
