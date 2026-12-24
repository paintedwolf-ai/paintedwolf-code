package command

import (
	"context"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func (r *programRun) lookupCustodyURLs(ctx context.Context, normPaths []string) ([]string, error) {
	if len(normPaths) == 0 {
		return nil, nil
	}
	stored, err := r.storedCustody(ctx)
	if err != nil {
		return nil, err
	}
	return r.provenance.origins.ofAll(normPaths, stored), nil
}

// storedCustody reads what the session and its chat had recorded about files.
func (r *programRun) storedCustody(ctx context.Context) (evidence.RecordedOrigins, error) {
	return r.storedCustodyFrom(ctx, r.custody)
}

func (r *programRun) storedCustodyFrom(ctx context.Context, store programCustodyReader) (evidence.RecordedOrigins, error) {
	var stored sessionOrigins
	for _, id := range slices.Compact([]string{r.tc.Identity.SessionID, r.tc.ChatSessionID()}) {
		if id == "" || store == nil {
			continue
		}
		origins, err := store.ExternalCustody(ctx, id, r.projectDir())
		if err != nil {
			return nil, err
		}
		stored = append(stored, origins)
	}
	return stored, nil
}

// sessionOrigins joins the records of a session and its chat.
type sessionOrigins []evidence.RecordedOrigins

func (s sessionOrigins) Of(path string) []string {
	var urls []string
	for _, origins := range s {
		urls = appendUniqueProvenanceStrings(urls, origins.Of(path)...)
	}
	return urls
}

func (s sessionOrigins) Within(folder string) []evidence.FileOrigin {
	var within []evidence.FileOrigin
	for _, origins := range s {
		within = append(within, origins.Within(folder)...)
	}
	return within
}

// fileChangeObserver follows the origin of files through one operation of a
// command. The stored record is read once.
func (r *programRun) fileChangeObserver(ctx context.Context, tracker *opProvenanceTracker) func() (func(...evidence.FileChange), error) {
	return sync.OnceValues(func() (func(...evidence.FileChange), error) {
		stored, err := r.storedCustody(ctx)
		if err != nil {
			return nil, unreadableOrigins(ctx, err)
		}
		return func(changes ...evidence.FileChange) {
			for _, change := range changes {
				r.recordFileChange(change, tracker, stored)
			}
		}, nil
	})
}

// unreadableOrigins refuses an operation before its first effect.
func unreadableOrigins(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return err
	}
	slog.ErrorContext(ctx, "the origins of files cannot be read", "error", err)
	return &toolrejection.ToolReject{Code: policycode.FileOriginUnreadable, BeforeEffect: true}
}

func (r *programRun) recordFileChange(change evidence.FileChange, tracker *opProvenanceTracker, stored evidence.RecordedOrigins) {
	origins := &r.provenance.origins
	path := r.normalizeProvenancePath(change.Path)
	switch change.Kind {
	case evidence.FileWritten:
		if urls := r.originsOfContent(change, tracker, stored); !slices.Equal(origins.of(path, stored), urls) {
			origins.replace(path, urls, change.Folder)
		}
	case evidence.FileJoined:
		urls := r.originsOfContent(change, tracker, stored)
		for _, from := range change.From {
			for _, inside := range origins.within(r.normalizeProvenancePath(from), stored) {
				urls = appendUniqueProvenanceStrings(urls, inside.URLs...)
			}
		}
		origins.add(path, urls, change.Folder)
	case evidence.FileMoved:
		origins.move(r.normalizeProvenancePath(change.From[0]), path, change.Folder, stored)
	case evidence.FileRemoved:
		origins.replace(path, nil, change.Folder)
	}
}

func (r *programRun) originsOfContent(change evidence.FileChange, tracker *opProvenanceTracker, stored evidence.RecordedOrigins) []string {
	var urls []string
	if change.Program {
		urls, _ = tracker.contentOrigins(func(paths []string) ([]string, error) { return r.provenance.origins.ofAll(paths, stored), nil })
		urls = appendUniqueProvenanceStrings(urls, r.pipedExternalURLs()...)
	}
	for _, path := range change.From {
		urls = appendUniqueProvenanceStrings(urls, r.provenance.origins.of(r.normalizeProvenancePath(path), stored)...)
		if content, err := filepath.EvalSymlinks(path); err == nil && content != path {
			urls = appendUniqueProvenanceStrings(urls, r.provenance.origins.of(r.normalizeProvenancePath(content), stored)...)
		}
	}
	return urls
}
