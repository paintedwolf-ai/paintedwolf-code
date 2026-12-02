// Package contentblob stores model-output and evidence bodies by digest.
// Callers commit object metadata and references in the same transaction.
package contentblob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/bytebound"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/zstdcodec"
)

// Dir is the host-data-relative prefix content-addressed bodies live under.
const Dir = "model-content"

const shaHexLen = sha256.Size * 2

// ErrMissing reports a digest whose object file is gone.
var ErrMissing = errors.New("content blob file is missing")

// ErrDamaged identifies stored bytes that cannot be decompressed.
var ErrDamaged = errors.New("content blob cannot be decoded")

// StoreFor resolves content storage under the project's host data directory.
func StoreFor(dataDir, projectID string) blobstore.Store {
	return blobstore.Store{Root: project.HostDataDir(dataDir, projectID), Dir: Dir}
}

// RelPath validates a digest and uses its first two characters as the shard.
func RelPath(sha string) (string, error) {
	sha = strings.ToLower(strings.TrimSpace(sha))
	if len(sha) != shaHexLen {
		return "", fmt.Errorf("contentblob: invalid digest %q", sha)
	}
	if _, err := hex.DecodeString(sha); err != nil {
		return "", fmt.Errorf("contentblob: invalid digest %q: %w", sha, err)
	}
	return filepath.Join(Dir, sha[:2], sha[2:]), nil
}

// Write returns the digest, plaintext size, and compressed size.
// Existing objects with the same digest are reused.
func Write(ctx context.Context, store blobstore.Store, plaintext []byte) (sha string, byteSize, storedSize int64, err error) {
	if !store.Available() {
		return "", 0, 0, blobstore.ErrNoStore
	}
	sum := sha256.Sum256(plaintext)
	sha = hex.EncodeToString(sum[:])
	rel, err := RelPath(sha)
	if err != nil {
		return "", 0, 0, err
	}
	byteSize = int64(len(plaintext))
	abs := filepath.Join(store.Root, filepath.FromSlash(rel))
	if info, statErr := os.Stat(abs); statErr == nil {
		if existing, readErr := Read(store, sha); readErr == nil {
			existingSum := sha256.Sum256(existing)
			if hex.EncodeToString(existingSum[:]) == sha {
				return sha, byteSize, info.Size(), nil
			}
		}
		// Stored bytes at this digest failed verification; replace atomically
		// with the new verified bytes via staged temp sibling + rename.
	}
	limit := bytebound.Materialization(byteSize)
	if limit <= 0 {
		limit = 1
	}
	if _, err := store.PutAt(ctx, rel, bytes.NewReader(plaintext), limit); err != nil {
		return "", 0, 0, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", 0, 0, fmt.Errorf("contentblob: stat written blob: %w", err)
	}
	return sha, byteSize, info.Size(), nil
}

// Read returns the decompressed bytes of one digest.
func Read(store blobstore.Store, sha string) ([]byte, error) {
	if !store.Available() {
		return nil, blobstore.ErrNoStore
	}
	rel, err := RelPath(sha)
	if err != nil {
		return nil, err
	}
	abs := filepath.Join(store.Root, filepath.FromSlash(rel))
	raw, err := os.ReadFile(abs)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrMissing, sha)
	}
	if err != nil {
		return nil, err
	}
	plain, err := zstdcodec.Decompress(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDamaged, err)
	}
	return plain, nil
}
