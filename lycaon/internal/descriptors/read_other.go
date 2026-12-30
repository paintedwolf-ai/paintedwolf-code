//go:build !unix

package descriptors

import (
	"context"
	"io"
	"os"
)

// FileReady reports whether f has bytes buffered without blocking.
func FileReady(_ *os.File) bool { return false }

// ReadFileContext reads from f after checking cancellation contexts.
func ReadFileContext(ctx, scopeCtx context.Context, f *os.File, b []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if scopeCtx != nil && scopeCtx.Err() != nil {
		return 0, io.EOF
	}
	return f.Read(b)
}
