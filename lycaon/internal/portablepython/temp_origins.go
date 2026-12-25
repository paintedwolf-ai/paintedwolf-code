package portablepython

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// tempOrigins reports where the files in the shared temporary directory come
// from. A program changes these in place, so what it writes to a file is of all
// that it has read and received until it ends.
type tempOrigins struct {
	ctx    context.Context
	dir    string
	record func(...evidence.FileChange)

	mu      sync.Mutex
	written map[string]evidence.FileChangeKind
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
	return &tempOrigins{ctx: ctx, dir: dir, record: record, written: map[string]evidence.FileChangeKind{}}, nil
}

func (o *tempOrigins) Opened(name string, read, written, emptied bool) {
	path := filepath.Join(o.dir, filepath.FromSlash(name))
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	kind, known := o.written[path]
	if ownContent := known && kind == evidence.FileWritten; read && !emptied && !ownContent {
		evidence.ReportContentRead(o.ctx, path)
	}
	if written && emptied {
		o.written[path] = evidence.FileWritten
	} else if written && !known {
		o.written[path] = evidence.FileJoined
	}
}

func (o *tempOrigins) Moved(from, to string, folder bool) {
	from, to = filepath.Join(o.dir, filepath.FromSlash(from)), filepath.Join(o.dir, filepath.FromSlash(to))
	if from == to {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.record(evidence.FileChange{Kind: evidence.FileMoved, Path: to, From: []string{from}, Folder: folder})
	delete(o.written, to)
	fromSlash := filepath.ToSlash(from)
	for path, kind := range maps.Clone(o.written) {
		if inside, ok := cutTempPathPrefix(path, fromSlash); ok {
			delete(o.written, path)
			o.written[filepath.Join(to, filepath.FromSlash(inside))] = kind
		}
	}
}

func cutTempPathPrefix(path, fromSlash string) (string, bool) {
	pathSlash := strings.ReplaceAll(path, `\`, "/")
	fromSlash = strings.ReplaceAll(fromSlash, `\`, "/")
	if pathSlash == fromSlash {
		return "", true
	}
	rel, ok := strings.CutPrefix(pathSlash, fromSlash+"/")
	if !ok {
		return "", false
	}
	return rel, true
}

func (o *tempOrigins) Removed(name string, folder bool) {
	path := filepath.Join(o.dir, filepath.FromSlash(name))
	o.mu.Lock()
	defer o.mu.Unlock()
	o.record(evidence.FileChange{Kind: evidence.FileRemoved, Path: path, Folder: folder})
	delete(o.written, path)
}

// end reports the files that the program wrote, by the names they have now.
func (o *tempOrigins) end() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, path := range slices.Sorted(maps.Keys(o.written)) {
		o.record(evidence.FileChange{Kind: o.written[path], Path: path, Program: true})
	}
}
