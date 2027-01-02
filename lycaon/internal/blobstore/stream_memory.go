package blobstore

import (
	"context"
	"fmt"
	"io"

	"github.com/lycaon/lycaon/internal/bytebound"
)

// StreamMemoryAdmission reserves codec working storage against the enclosing
// program. It must refuse unavailable capacity rather than wait for a lease
// held by the same program's blocked producer or consumer.
type StreamMemoryAdmission interface {
	Reserve(context.Context, int64) (func(), error)
}

// PutStream stores r through the common staging and commit path. When claim is
// non-empty, its retention marker is recorded under the same lock that commits
// the text, including when identical content already exists. stored hears how
// many bytes lie on disk after each write; the compressor holds back at most
// one block. A commit that completed is never undone by a later cancellation.
func (s Store) PutStream(ctx context.Context, name string, r io.Reader, limit bytebound.Materialization, memory StreamMemoryAdmission, claim string, stored func(int64)) (Blob, error) {
	if memory == nil {
		return Blob{}, fmt.Errorf("blobstore: stream codec admission required")
	}
	return s.put(ctx, name, r, limit, memory, claim, stored)
}
