//go:build !unix

package commandprogram

import (
	"context"
	"io"
	"os"
)

func osFileReady(_ *os.File) bool { return false }

func readOSFileContext(ctx, scopeCtx context.Context, f *os.File, b []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if scopeCtx != nil && scopeCtx.Err() != nil {
		return 0, io.EOF
	}
	return f.Read(b)
}
