package db

import (
	"context"
	"errors"
)

// ReleasedKind names what the released files were kept for.
type ReleasedKind string

const (
	ReleasedSession      ReleasedKind = "session"
	ReleasedScan         ReleasedKind = "scan"
	ReleasedWorkerFolder ReleasedKind = "worker_folder"
)

// ReleasedFiles names the files of kind that a record of this store let go. A
// name the store never held is absent, so its files stay.
func (q *Queries) ReleasedFiles(ctx context.Context, kind ReleasedKind) ([]string, error) {
	return q.ListReleasedFiles(ctx, string(kind))
}

// ReleaseFiles records files that no record names yet, so that a crash before
// one does leaves them to the clean-up.
func (q *Queries) ReleaseFiles(ctx context.Context, kind ReleasedKind, name string) error {
	return q.RecordReleasedFile(ctx, RecordReleasedFileParams{Kind: string(kind), Name: name})
}

// ForgetReleased drops the names whose files are gone.
func (q *Queries) ForgetReleased(ctx context.Context, kind ReleasedKind, names []string) error {
	var errs []error
	for _, name := range names {
		if err := q.DeleteReleasedFile(ctx, DeleteReleasedFileParams{Kind: string(kind), Name: name}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
