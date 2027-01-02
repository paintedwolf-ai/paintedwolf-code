package library

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/zricethezav/gitleaks/v8/sources"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/pkg/api"
)

// unreadFiles names the files one scan could not read, each of its readers
// once per file. Readers may report at the same time.
type unreadFiles struct {
	mu      sync.Mutex
	reasons map[unreadFile]string
}

type unreadFile struct{ path, reader string }

// add keeps the first reason: later ones follow from it.
func (u *unreadFiles) add(file unreadFile, reason string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.reasons == nil {
		u.reasons = make(map[unreadFile]string)
	}
	if _, known := u.reasons[file]; !known {
		u.reasons[file] = reason
	}
}

// gaps lists the unread files in a stable order.
func (u *unreadFiles) gaps() []api.ScanWarning {
	u.mu.Lock()
	defer u.mu.Unlock()
	files := slices.SortedFunc(maps.Keys(u.reasons), func(a, b unreadFile) int {
		return cmp.Or(strings.Compare(a.path, b.path), strings.Compare(a.reader, b.reader))
	})
	out := make([]api.ScanWarning, 0, len(files))
	for _, file := range files {
		out = append(out, api.ScanWarning{Kind: api.ScanWarningTargetUnscanned, File: file.path, Message: u.reasons[file]})
	}
	return out
}

// reportingFiles is the secret engine's file source. The engine logs a file it
// could not read and goes on, so the source names the file here on its way.
type reportingFiles struct {
	files  *sources.Files
	unread *unreadFiles
}

func (r *reportingFiles) Fragments(ctx context.Context, yield sources.FragmentsFunc) error {
	return r.files.Fragments(ctx, func(fragment sources.Fragment, err error) error {
		if err != nil {
			r.unread.add(unreadFile{path: fragment.FilePath}, "the file could not be read: "+fspath.UnreadReason(err))
			if fragment.Raw == "" {
				return nil
			}
		}
		return yield(fragment, nil)
	})
}
