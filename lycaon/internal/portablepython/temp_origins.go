package portablepython

import (
	"context"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// tempOrigins reports where the files in the shared temporary directory come
// from as each read, creation, write, move, or removal occurs.
type tempOrigins struct {
	ctx    context.Context
	dir    string
	record func(...evidence.FileChange)
	mu     sync.Mutex
}

var _ pythonruntime.TempFileObserver = (*tempOrigins)(nil)

func followTempFiles(ctx context.Context, dir string) (*tempOrigins, error) {
	record, err := evidence.BeginFileChanges(ctx)
	if err != nil {
		return nil, err
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return nil, err
	}
	return &tempOrigins{ctx: ctx, dir: dir, record: record}, nil
}

func (o *tempOrigins) resolve(name string) string {
	path := filepath.Join(o.dir, filepath.FromSlash(name))
	if target, err := filepath.EvalSymlinks(path); err == nil {
		return target
	}
	return path
}

func (o *tempOrigins) Read(name string) {
	path := o.resolve(name)
	o.mu.Lock()
	defer o.mu.Unlock()
	evidence.ReportContentRead(o.ctx, path)
}

func (o *tempOrigins) Changed(name string, replaced bool) {
	path := o.resolve(name)
	kind := evidence.FileJoined
	if replaced {
		kind = evidence.FileWritten
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.record(evidence.FileChange{Kind: kind, Path: path, Program: true})
}

func (o *tempOrigins) Moved(from, to string, folder bool) {
	from, to = filepath.Join(o.dir, filepath.FromSlash(from)), filepath.Join(o.dir, filepath.FromSlash(to))
	if from == to {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.record(evidence.FileChange{Kind: evidence.FileMoved, Path: to, From: []string{from}, Folder: folder})
}

func (o *tempOrigins) Removed(name string, folder bool) {
	path := filepath.Join(o.dir, filepath.FromSlash(name))
	o.mu.Lock()
	defer o.mu.Unlock()
	o.record(evidence.FileChange{Kind: evidence.FileRemoved, Path: path, Folder: folder})
}

func (o *tempOrigins) BeforeWrite(name string) error {
	_, err := evidence.BeginFileChanges(o.ctx, evidence.FileChange{Kind: evidence.FileJoined, Path: o.resolve(name), Program: true})
	return err
}

func (o *tempOrigins) BeforeMove(from, to string, folder bool) error {
	_, err := evidence.BeginFileChanges(o.ctx, evidence.FileChange{
		Kind: evidence.FileMoved, Path: filepath.Join(o.dir, filepath.FromSlash(to)),
		From: []string{filepath.Join(o.dir, filepath.FromSlash(from))}, Folder: folder,
	})
	return err
}
