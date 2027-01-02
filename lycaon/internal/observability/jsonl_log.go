package observability

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"

	"github.com/lycaon/lycaon/internal/debugpaths"
	"github.com/lycaon/lycaon/internal/debugretention"
)

type jsonlDebugLog struct {
	path string
	mu   sync.Mutex
	f    *debugretention.File
	refs *bodyRefs
}

func openJSONLDebugLog(kind debugpaths.Kind) (*jsonlDebugLog, error) {
	return openJSONLDebugLogAt(debugpaths.FilePath(kind))
}

// openJSONLDebugLogAt opens a sibling capture log.
func openJSONLDebugLogAt(path string) (*jsonlDebugLog, error) {
	return openJSONLDebugLogWithCap(path, debugretention.DefaultConfig().MaxFileBytes)
}

func openJSONLDebugLogWithCap(path string, maxBytes int64) (*jsonlDebugLog, error) {
	f, err := debugretention.OpenFile(path, maxBytes)
	if err != nil {
		return nil, fmt.Errorf("open debug log: %w", err)
	}
	return &jsonlDebugLog{path: path, f: f}, nil
}

func (l *jsonlDebugLog) close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f != nil {
		_ = l.f.Close()
		l.f = nil
	}
	l.refs = nil
}

func (l *jsonlDebugLog) write(entry any) {
	if l == nil {
		return
	}
	data, err := marshalJSONLLine(entry)
	if err != nil {
		slog.Warn("debug log marshal failed", "path", l.path, "err", err)
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return
	}
	if _, err := l.f.Write(data); err != nil {
		slog.Warn("debug log write failed", "path", l.path, "err", err)
	}
}

// writeWithBodyRefs builds and writes a record atomically under the log lock so
// body references stay consistent across part rollovers, single-stream
// truncations, cap refusals, and write errors.
func (l *jsonlDebugLog) writeWithBodyRefs(build func(*stagedBodyRefs) any) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return
	}
	if l.refs == nil {
		l.refs = newBodyRefs(maxBodyRefs)
	}

	currentPart := l.f.Part()
	staged := l.refs.stage(currentPart)
	data, err := marshalJSONLLine(build(staged))
	if err != nil {
		slog.Warn("debug log marshal failed", "path", l.path, "err", err)
		return
	}
	if int64(len(data)) > l.f.MaxBytes() {
		if _, err := l.f.Write(data); err != nil {
			slog.Warn("debug log write failed", "path", l.path, "err", err)
		}
		return
	}
	if l.f.FitsWithoutTruncation(len(data)) {
		if _, err := l.f.Write(data); err != nil {
			slog.Warn("debug log write failed", "path", l.path, "err", err)
			return
		}
		staged.commit()
		return
	}

	if l.f.ContinuesInNextPart() {
		// Rolling over to the next part keeps all earlier parts on disk, so
		// existing body references remain valid; re-stage against the next part
		// number so references to earlier parts name their origin part.
		nextStaged := l.refs.stage(currentPart + 1)
		nextData, err := marshalJSONLLine(build(nextStaged))
		if err != nil {
			slog.Warn("debug log marshal failed", "path", l.path, "err", err)
			return
		}
		if int64(len(nextData)) > l.f.MaxBytes() {
			if _, err := l.f.Write(nextData); err != nil {
				slog.Warn("debug log write failed", "path", l.path, "err", err)
			}
			return
		}
		if _, err := l.f.Write(nextData); err != nil {
			slog.Warn("debug log write failed", "path", l.path, "err", err)
			return
		}
		nextStaged.commit()
		return
	}

	// Single-stream fallback: writing data would truncate the file; rebuild
	// against an empty reference set so the new segment begins with full bodies.
	fresh := newBodyRefs(l.refs.limit)
	freshStaged := fresh.stage(currentPart)
	fullData, err := marshalJSONLLine(build(freshStaged))
	if err != nil {
		slog.Warn("debug log marshal failed", "path", l.path, "err", err)
		return
	}
	if int64(len(fullData)) > l.f.MaxBytes() {
		if _, err := l.f.Write(fullData); err != nil {
			slog.Warn("debug log write failed", "path", l.path, "err", err)
		}
		return
	}
	if _, err := l.f.Write(fullData); err != nil {
		// Truncate may have occurred before the write failed; drop known refs so
		// later records cannot point at bodies removed from the file.
		l.refs.clear()
		slog.Warn("debug log write failed", "path", l.path, "err", err)
		return
	}
	freshStaged.commit()
	l.refs = fresh
}

func marshalJSONLLine(entry any) ([]byte, error) {
	data, err := json.Marshal(entry)
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}
