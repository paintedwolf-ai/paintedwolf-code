// Package securityoverlay is the one way a device or project overlay merges
// into a bundled security catalog. An overlay only tightens: it may add
// entries under new IDs or add members to a set whose every member adds an
// ask, and it can never replace, remove or loosen a bundled entry.
package securityoverlay

import (
	"errors"
	"fmt"
)

// ErrCollision is the class of every refused overlay entry.
var ErrCollision = errors.New("overlay entry collides with an existing entry")

// CollisionError names the catalog and the ID an overlay entry tried to reuse.
type CollisionError struct {
	Catalog string
	ID      string
	// Index is the entry's place in its layer.
	Index int
}

func (e *CollisionError) Error() string {
	return fmt.Sprintf("%s: overlay entry %q collides with an existing entry; an overlay may add new IDs only", e.Catalog, e.ID)
}

func (e *CollisionError) Unwrap() error { return ErrCollision }

// AddNew appends each overlay layer's entries to the bundled ones. An entry
// whose ID is already present, bundled or from an earlier layer, is refused
// with a CollisionError, so no overlay replaces what the catalog declares.
func AddNew[T any](catalog string, id func(T) string, bundled []T, layers ...[]T) ([]T, error) {
	seen := make(map[string]struct{}, len(bundled))
	out := make([]T, 0, len(bundled))
	for _, entry := range bundled {
		seen[id(entry)] = struct{}{}
		out = append(out, entry)
	}
	for _, layer := range layers {
		for i, entry := range layer {
			key := id(entry)
			if _, ok := seen[key]; ok {
				return nil, &CollisionError{Catalog: catalog, ID: key, Index: i}
			}
			seen[key] = struct{}{}
			out = append(out, entry)
		}
	}
	return out, nil
}

// Union adds overlay members to a bundled set in which every member is a
// reason to ask. Members are kept in first-seen order; nothing is removed.
func Union[T comparable](bundled []T, layers ...[]T) []T {
	seen := make(map[T]struct{}, len(bundled))
	out := make([]T, 0, len(bundled))
	add := func(members []T) {
		for _, m := range members {
			if _, ok := seen[m]; ok {
				continue
			}
			seen[m] = struct{}{}
			out = append(out, m)
		}
	}
	add(bundled)
	for _, layer := range layers {
		add(layer)
	}
	return out
}
