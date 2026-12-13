package git

import "errors"

// ErrNotRepository reports a path outside a worktree.
var ErrNotRepository = errors.New("not a git repository")

// ErrRefNotFound reports a ref absent from loose, per-worktree and packed storage.
var ErrRefNotFound = errors.New("ref not found")
