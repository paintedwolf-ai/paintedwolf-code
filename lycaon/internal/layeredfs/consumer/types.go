// Package consumer reports what a mounted worker view changed relative to its
// base, in time proportional to the changed entries.
package consumer

import (
	"errors"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// ErrCheckpointNotConfigured is returned when a checkpoint is asked for without a store.
var ErrCheckpointNotConfigured = errors.New("consumer: checkpoint store is not configured")

// DivergenceKind classifies a private worker change relative to the underlying source.
type DivergenceKind string

const (
	DivergenceAdded       DivergenceKind = "added"
	DivergenceModified    DivergenceKind = "modified"
	DivergenceDeleted     DivergenceKind = "deleted"
	DivergenceRenamed     DivergenceKind = "renamed"
	DivergenceReplacedDir DivergenceKind = "replaced_dir"
)

// DivergenceEntry describes one logical change in a worker view or published checkpoint.
type DivergenceEntry struct {
	Path         layeredfs.QualifiedPath
	PreviousPath *layeredfs.QualifiedPath
	Kind         DivergenceKind
	EntryKind    layeredfs.EntryKind
}
