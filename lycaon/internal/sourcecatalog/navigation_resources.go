package sourcecatalog

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"
)

// navigationResources reuses one confined descriptor of the root's folder. Active
// filesystem readers pin it across catalog eviction and drain; structural readers pin
// their immutable generation separately.
type navigationResources struct {
	mu      sync.Mutex
	held    *heldFolder
	users   int
	idle    chan struct{}
	retired bool
}

// heldFolder stays open while a reader uses it, also when another has replaced it.
type heldFolder struct {
	root  *os.Root
	info  os.FileInfo
	users int
}

func holdFolder(path string) (*heldFolder, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	info, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	return &heldFolder{root: root, info: info}, nil
}

// Acquire never waits for the disk with the lock held, so a drain does not either.
// It keeps the folder it first opened: only a pass that also discards what was read
// from that folder takes another.
func (n *navigationResources) Acquire(ctx context.Context, path string) (*os.Root, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.retired && n.held == nil {
		n.mu.Unlock()
		opened, err := holdFolder(path)
		n.mu.Lock()
		if err != nil {
			return nil, nil, err
		}
		if n.retired || n.held != nil {
			defer func() { _ = opened.root.Close() }()
		} else {
			n.held = opened
		}
	}
	if n.retired {
		return nil, nil, errors.New("source navigation is draining")
	}
	if n.users == 0 {
		n.idle = make(chan struct{})
	}
	held := n.held
	n.users++
	held.users++
	var once sync.Once
	return held.root, func() { once.Do(func() { n.release(held) }) }, nil
}

// successor opens the folder at path if it is another than the one held. A folder
// that cannot be opened succeeds nobody; the pass that reads it names the error.
func (n *navigationResources) successor(path string) *heldFolder {
	n.mu.Lock()
	held := n.held
	n.mu.Unlock()
	if held == nil {
		return nil
	}
	now, err := os.Stat(path)
	if err != nil || os.SameFile(held.info, now) {
		return nil
	}
	next, err := holdFolder(path)
	if err != nil {
		return nil
	}
	return next
}

// succeed puts next in the place of the held folder.
func (n *navigationResources) succeed(next *heldFolder) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.closeUnusedLocked()
	n.held = next
	if n.retired && n.users == 0 {
		n.closeUnusedLocked()
	}
}

func (n *navigationResources) release(held *heldFolder) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.users--
	held.users--
	if held.users == 0 && held != n.held {
		_ = held.root.Close()
	}
	if n.users == 0 {
		if n.retired {
			n.closeUnusedLocked()
		}
		close(n.idle)
	}
}

// closeUnusedLocked lets the held folder go; its last reader closes one in use.
func (n *navigationResources) closeUnusedLocked() {
	if n.held != nil && n.held.users == 0 {
		_ = n.held.root.Close()
	}
	n.held = nil
}

func (n *navigationResources) Drain() <-chan struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.retired = true
	if n.users == 0 {
		n.closeUnusedLocked()
		return nil
	}
	return n.idle
}

func (n *navigationResources) Retired() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.retired
}

func (n *navigationResources) Active() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.users > 0
}

func (s *indexStore) acquireIndex(ctx context.Context) (*sql.DB, *os.Root, func(), error) {
	db, err := openTreeDB(ctx, s.file)
	if err != nil {
		return nil, nil, nil, err
	}
	if _, err := db.ExecContext(ctx, indexSchema); err != nil {
		_ = db.Close()
		return nil, nil, nil, err
	}
	root, err := os.OpenRoot(s.root.Path)
	if err != nil {
		_ = db.Close()
		return nil, nil, nil, err
	}
	return db, root, func() { _ = root.Close(); _ = db.Close() }, nil
}
