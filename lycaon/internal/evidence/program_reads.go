package evidence

import (
	"context"
	"sync"
)

type programReadsKey struct{}

type programRead struct{ rootID, path, sha256 string }

// programReads holds the file contents that the commands of one program read.
type programReads struct {
	mu   sync.Mutex
	seen map[programRead]struct{}
}

// WithProgramReads makes ctx remember which file contents a program reads.
func WithProgramReads(ctx context.Context) context.Context {
	return context.WithValue(ctx, programReadsKey{}, &programReads{seen: map[programRead]struct{}{}})
}

// NoteProgramRead records that the program read a file with this content.
func NoteProgramRead(ctx context.Context, rootID, path, sha256 string) {
	reads, ok := ctx.Value(programReadsKey{}).(*programReads)
	if !ok || path == "" || sha256 == "" {
		return
	}
	reads.mu.Lock()
	defer reads.mu.Unlock()
	reads.seen[programRead{rootID, path, sha256}] = struct{}{}
}

// ProgramHasRead reports whether the program read the file with this content.
func ProgramHasRead(ctx context.Context, rootID, path, sha256 string) bool {
	reads, ok := ctx.Value(programReadsKey{}).(*programReads)
	if !ok {
		return false
	}
	reads.mu.Lock()
	defer reads.mu.Unlock()
	_, read := reads.seen[programRead{rootID, path, sha256}]
	return read
}
