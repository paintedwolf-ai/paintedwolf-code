package sourceblob

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/fseffect"
)

// Put stores a complete payload already held in memory.
func (s *Store) Put(ctx context.Context, sha string, plain []byte) (rel string, stored int64, oids GitOIDs, err error) {
	objects, err := s.PutMany(ctx, []Body{{SHA256: sha, Plain: plain}})
	if err != nil {
		return "", 0, GitOIDs{}, err
	}
	return objects[0].Rel, objects[0].Stored, objects[0].GitOIDs, nil
}

// Body is content to store under its digest.
type Body struct {
	SHA256 string
	Plain  []byte
}

// Object is stored content.
type Object struct {
	Rel    string
	Stored int64
	GitOIDs
}

// putTogether bounds the files one flush covers and holds open.
const putTogether = 64

// PutMany stores bodies and returns once all are stable. No object has its name
// before its bytes are stable, and a caller refers to none before the return.
func (s *Store) PutMany(ctx context.Context, bodies []Body) ([]Object, error) {
	if s == nil {
		return nil, fmt.Errorf("content store unavailable")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	objects := make([]Object, 0, len(bodies))
	for chunk := range slices.Chunk(bodies, putTogether) {
		stored, err := s.putChunk(ctx, chunk)
		if err != nil {
			return nil, err
		}
		objects = append(objects, stored...)
	}
	return objects, nil
}

func (s *Store) putChunk(ctx context.Context, bodies []Body) ([]Object, error) {
	objects := make([]Object, 0, len(bodies))
	batch := publicationBatch{store: s}
	defer batch.close()
	for _, body := range bodies {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if ContentSHA(body.Plain) != strings.ToLower(strings.TrimSpace(body.SHA256)) {
			return nil, fmt.Errorf("content sha mismatch")
		}
		rel, err := RelPath(body.SHA256)
		if err != nil {
			return nil, err
		}
		compressed, err := compressBytes(ctx, body.Plain)
		if err != nil {
			return nil, err
		}
		objects = append(objects, Object{Rel: rel, Stored: int64(len(compressed)), GitOIDs: ContentGitOIDs(body.Plain)})
		matched, err := s.matchesObjectBytes(ctx, rel, compressed)
		if err != nil {
			return nil, err
		}
		if matched && s.nameStable(rel) {
			continue
		}
		if err := batch.stage(ctx, rel, compressed); err != nil {
			return nil, err
		}
	}
	return objects, batch.publish()
}

func compressBytes(ctx context.Context, plain []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	out.Grow(len(plain) + 32)
	encoder, err := acquireEncoder(&out)
	if err != nil {
		return nil, err
	}
	defer releaseEncoder(encoder)
	if _, err := encoder.Write(plain); err != nil {
		_ = encoder.Close()
		return nil, err
	}
	if err := encoder.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), ctx.Err()
}

// namesInPublication holds objects that may have a name a power cut can undo.
// Several stores may share one root.
var namesInPublication sync.Map

// nameStable reports whether an object found under its name keeps it. Ask after
// finding it: a publication enters its names before it gives them.
func (s *Store) nameStable(rel string) bool {
	_, pending := namesInPublication.Load(filepath.Join(s.root, rel))
	return !pending
}

// publicationBatch holds complete objects until they get their names together.
type publicationBatch struct {
	store    *Store
	staged   []*fseffect.Replacement
	names    []string
	restores []func()
}

func (b *publicationBatch) stage(ctx context.Context, rel string, compressed []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(b.store.root, 0o700); err != nil {
		return fmt.Errorf("create content object root: %w", err)
	}
	name := filepath.Join(b.store.root, rel)
	restoreMode, err := prepareObjectPublication(name)
	if err != nil {
		return err
	}
	b.restores = append(b.restores, restoreMode)
	replacement, _, err := fseffect.StageReplace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: b.store.root, Rel: rel},
		Source:   bytes.NewReader(compressed), Mode: 0o400, DirMode: 0o700,
		BeforeCommit: func(fseffect.Target, fseffect.Result) error { return ctx.Err() },
	})
	if err != nil {
		return fmt.Errorf("stage content object: %w", err)
	}
	b.staged = append(b.staged, replacement)
	b.names = append(b.names, name)
	return nil
}

func (b *publicationBatch) publish() error {
	if len(b.staged) == 0 {
		return nil
	}
	for _, name := range b.names {
		namesInPublication.Store(name, struct{}{})
	}
	if err := fseffect.CommitTogether(b.staged); err != nil {
		return fmt.Errorf("commit content object: %w", err)
	}
	for _, name := range b.names {
		namesInPublication.Delete(name)
	}
	return nil
}

func (b *publicationBatch) close() {
	for _, replacement := range b.staged {
		replacement.Close()
	}
	for _, restore := range b.restores {
		restore()
	}
}
