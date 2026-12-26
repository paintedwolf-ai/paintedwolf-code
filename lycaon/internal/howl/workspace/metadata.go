package workspace

import (
	"context"
	"io"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Metadata must remain independent of source capture. Even if a future
// catalog view requests a source relation, this capability cannot load it.
type metadataSource struct{}

func (metadataSource) Load(context.Context, []string) (relation.Snapshot, error) {
	return relation.Snapshot{}, ErrUnavailable
}
func (metadataSource) Close() error { return nil }

func (f *Frame) Metadata(ctx context.Context, dir string, entry Entry, budget relation.Budget) (shell.Metadata, error) {
	broker, err := f.StoredBroker(dir, false, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return metadataSource{}, metadataSource{}, nil
	})
	if err != nil {
		return shell.Metadata{}, err
	}
	current, err := f.Lookup(entry.Name)
	if err != nil {
		return shell.Metadata{}, err
	}
	if entry != current {
		return shell.Metadata{}, ErrStale
	}
	return shell.Inspect(ctx, shell.Invocation{Args: []string{filepath.Join(dir, current.Name)}, Budget: budget, Broker: broker})
}

// ReviewOperand supplies no source capability. The operand exists solely
// inside the broker and cannot be passed to the device filesystem.
func (f *Frame) ReviewOperand(entry Entry, budget relation.Budget, write bool) (shell.Invocation, error) {
	var empty shell.Invocation
	if f == nil || f.area.directory == nil || budget == nil || write && entry.root.ReadOnly {
		return empty, ErrUnavailable
	}
	if current, err := f.Lookup(entry.Name); err != nil {
		return empty, err
	} else if current != entry {
		return empty, ErrStale
	}
	dir := filepath.Join(f.area.directory.dir, f.namespace)
	b, err := f.StoredBroker(dir, write, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return metadataSource{}, metadataSource{}, nil
	})
	if err != nil {
		return empty, err
	}
	return shell.Invocation{Args: []string{filepath.Join(dir, entry.Name)}, Budget: budget, Broker: b}, nil
}
