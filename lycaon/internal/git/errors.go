package git

import (
	"errors"

	"github.com/lycaon/lycaon/internal/gitrepo"
)

// ErrNotRepository reports a path outside a worktree.
var ErrNotRepository = gitrepo.ErrNotRepository

// ErrRefNotFound reports a ref absent from loose, per-worktree and packed storage.
var ErrRefNotFound = errors.New("ref not found")
