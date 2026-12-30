package blobstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/lycaon/lycaon/internal/zstdcodec"
)

// createStagingTemp creates a temporary file inside stageDir, retrying
// MkdirAll + CreateTemp once if stageDir disappeared between creation and open.
func createStagingTemp(stageDir, pattern string) (*os.File, error) {
	return createStagingTempWith(stageDir, pattern, os.MkdirAll, os.CreateTemp)
}

func createStagingTempWith(
	stageDir, pattern string,
	mkdirAll func(string, os.FileMode) error,
	createTemp func(string, string) (*os.File, error),
) (*os.File, error) {
	if err := mkdirAll(stageDir, 0o700); err != nil {
		return nil, fmt.Errorf("create staging dir: %w", err)
	}
	tmp, err := createTemp(stageDir, pattern)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := mkdirAll(stageDir, 0o700); mkErr != nil {
			return nil, fmt.Errorf("create staging dir: %w", mkErr)
		}
		tmp, err = createTemp(stageDir, pattern)
	}
	if err != nil {
		return nil, fmt.Errorf("create staging file: %w", err)
	}
	return tmp, nil
}

// writeStage compresses source into tmp as it arrives, so an upload never lies
// on disk uncompressed. It returns the digest and size of the plain bytes.
func writeStage(ctx context.Context, tmp *os.File, source io.Reader, stored func(int64)) (digest string, size int64, err error) {
	hasher := sha256.New()
	plain := &countingReader{source: io.TeeReader(contextReader{ctx: ctx, source: source}, hasher)}
	if err := zstdcodec.CompressTo(&stageWriter{ctx: ctx, target: tmp, stored: stored}, plain); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hasher.Sum(nil)), plain.size, nil
}

type countingReader struct {
	source io.Reader
	size   int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.source.Read(p)
	r.size += int64(n)
	return n, err
}

type contextReader struct {
	ctx    context.Context
	source io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.source.Read(p)
}

// stageWriter reports how many bytes the staged file has after each write.
type stageWriter struct {
	ctx    context.Context
	target io.Writer
	size   int64
	stored func(int64)
}

func (w *stageWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := w.target.Write(p)
	w.size += int64(n)
	if w.stored != nil {
		w.stored(w.size)
	}
	return n, err
}
