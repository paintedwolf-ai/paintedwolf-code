package git

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/go-git/go-billy/v5/memfs"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

var (
	// ErrNoLocalHistory reports that the root has no local Git metadata or no
	// committed revision yet to compare against.
	ErrNoLocalHistory = errors.New("no local repository history")
	// ErrLocalHistoryOutsideFolder reports that .git is not a directory inside
	// the folder (for example a linked worktree or submodule gitdir file).
	ErrLocalHistoryOutsideFolder = errors.New("repository history lies outside the folder")
	errLocalTree                 = errors.New("local revision unavailable")
)

// LocalTreeCacheBytes is what an open tree keeps between reads.
const LocalTreeCacheBytes = 1 << 20

// LocalTree reads one pinned tree from the repository's own object store.
// It has no revision expression, transport, checkout or hook execution path.
type LocalTree struct {
	store *filesystem.Storage
	files localStore
	head  plumbing.Hash
	tree  plumbing.Hash
	max   int64
}

// OpenLocalTree accepts only repository metadata inside the admitted root.
// A linked metadata store requires its own authority and is not inferred.
func OpenLocalTree(root string, maxBytes int64) (*LocalTree, error) {
	if maxBytes <= 0 || !filepath.IsAbs(root) {
		return nil, errLocalTree
	}
	// Discovery follows gitdir files and probes parent repositories. Neither
	// is authorized by an attached root. Inspect only the exact admitted entry.
	files, err := openStore(root)
	if err != nil {
		return nil, err
	}
	store := filesystem.NewStorageWithOptions(files, cache.NewObjectLRU(LocalTreeCacheBytes), filesystem.Options{LargeObjectThreshold: maxBytes, AlternatesFS: memfs.New()})
	t := &LocalTree{store: store, files: files, max: maxBytes}
	success := false
	defer func() {
		if !success {
			_ = t.Close()
		}
	}()
	head, err := t.current()
	if err != nil {
		return nil, err
	}
	t.head = head
	commit, err := t.object(head, plumbing.CommitObject)
	if err != nil {
		return nil, err
	}
	first, _, ok := bytes.Cut(commit, []byte{'\n'})
	if !ok || !bytes.HasPrefix(first, []byte("tree ")) {
		return nil, errLocalTree
	}
	t.tree = plumbing.NewHash(string(first[5:]))
	if t.tree.IsZero() || t.tree.String() != string(first[5:]) {
		return nil, errLocalTree
	}
	success = true
	return t, nil
}

func (t *LocalTree) Close() error     { return errors.Join(t.store.Close(), t.files.root.Close()) }
func (t *LocalTree) Revision() string { return t.head.String() }
func (t *LocalTree) current() (plumbing.Hash, error) {
	head, found, err := readLooseRefIn(t.files.root, "HEAD", "HEAD")
	if err != nil || !found {
		return plumbing.ZeroHash, errLocalTree
	}
	var oid string
	if target, ok := headSymref(head); ok {
		refName := plumbing.ReferenceName(target)
		if !refName.IsBranch() || refName.Validate() != nil {
			return plumbing.ZeroHash, errLocalTree
		}
		oid, err = resolveRefIn(t.files.root, target, 0)
		if err != nil {
			if errors.Is(err, ErrRefNotFound) {
				return plumbing.ZeroHash, ErrNoLocalHistory
			}
			return plumbing.ZeroHash, errLocalTree
		}
	} else {
		oid = head
	}
	if len(oid) != 40 || !isObjectName(oid) {
		return plumbing.ZeroHash, errLocalTree
	}
	hash := plumbing.NewHash(oid)
	if hash.IsZero() {
		return plumbing.ZeroHash, errLocalTree
	}
	return hash, nil
}
func (t *LocalTree) Current() bool {
	head, err := t.current()
	return err == nil && head == t.head
}

func (t *LocalTree) object(id plumbing.Hash, kind plumbing.ObjectType) ([]byte, error) {
	size, err := t.store.EncodedObjectSize(id)
	if err != nil || size < 0 {
		return nil, errLocalTree
	}
	if size > t.max {
		if kind == plumbing.BlobObject {
			return nil, ErrBlobTooLarge
		}
		return nil, errLocalTree
	}
	obj, err := t.store.EncodedObject(kind, id)
	if err != nil || obj.Type() != kind || obj.Size() != size {
		return nil, errLocalTree
	}
	r, err := obj.Reader()
	if err != nil {
		return nil, errLocalTree
	}
	data, err := io.ReadAll(io.LimitReader(r, size+1))
	err = errors.Join(err, r.Close())
	if err != nil || int64(len(data)) != size || plumbing.ComputeHash(kind, data) != id {
		return nil, errLocalTree
	}
	return data, nil
}

// BlobSize returns the size of a file that Walk visited without reading it.
func (t *LocalTree) BlobSize(id string) (int64, error) {
	size, err := t.store.EncodedObjectSize(plumbing.NewHash(id))
	if err != nil || size < 0 {
		return 0, errLocalTree
	}
	return size, nil
}

// Blob reads a file that Walk visited.
func (t *LocalTree) Blob(id string) ([]byte, error) {
	return t.object(plumbing.NewHash(id), plumbing.BlobObject)
}

// Walk visits regular files only and opens none of them.
// Symlinks and submodules are never followed. The traversal is iterative,
// bounded independently of a user's file selection or tree depth. A folder
// object that cannot be read goes to missing and the rest of the tree is visited.
func (t *LocalTree) Walk(ctx context.Context, limit int, allow func(string, bool) bool, visit func(name, blob string) error, missing func(string)) error {
	type dir struct {
		path string
		oid  plumbing.Hash
	}
	stack := []dir{{oid: t.tree}}
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		tree, err := t.object(current.oid, plumbing.TreeObject)
		if err != nil {
			if current.path == "" {
				return err
			}
			if missing != nil {
				missing(current.path)
			}
			continue
		}
		for len(tree) > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			if limit <= 0 {
				return errLocalTree
			}
			limit--
			mode, rest, ok := bytes.Cut(tree, []byte{' '})
			if !ok {
				return errLocalTree
			}
			raw, rest, ok := bytes.Cut(rest, []byte{0})
			var hash plumbing.Hash
			if !ok || len(rest) < len(hash) {
				return errLocalTree
			}
			copy(hash[:], rest)
			tree = rest[len(hash):]
			entry := string(raw)
			if !fs.ValidPath(entry) || entry == "." || strings.ContainsAny(entry, "/\\") {
				return errLocalTree
			}
			name := filepath.ToSlash(filepath.Join(current.path, entry))
			if len(name) > 4096 {
				return errLocalTree
			}
			switch string(mode) {
			case "40000":
				if allow(name, true) {
					stack = append(stack, dir{name, hash})
				}
			case "100644", "100755":
				if !allow(name, false) {
					continue
				}
				if err := visit(name, hash.String()); err != nil {
					return err
				}
			case "120000", "160000":
			default:
				return errLocalTree
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}
