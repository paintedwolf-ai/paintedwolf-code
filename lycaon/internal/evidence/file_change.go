package evidence

import (
	"context"
	"strings"
)

// FileChange is what an operation did to one file or folder. Its paths are
// absolute.
type FileChange struct {
	Kind FileChangeKind
	Path string
	// From are the files and folders that gave Path its content.
	From []string
	// Program says that a program gave Path its content, which may be of all
	// that the operation has read and received so far.
	Program bool
	// Folder says that Path is a folder, and that the change holds for everything
	// in it that has none of its own.
	Folder bool
}

type FileChangeKind int

const (
	FileWritten FileChangeKind = iota // Path holds the content of From alone
	FileJoined                        // Path holds, or may hold, the content of From beside its own
	FileMoved                         // From is at Path now, with everything in it
	FileRemoved                       // Path was removed, with everything in it
)

type fileChangeObserverKey struct{}

// WithFileChangeObserver attaches the recorder of file origins to ctx.
func WithFileChangeObserver(ctx context.Context, begin func() (func(...FileChange), error)) context.Context {
	return context.WithValue(ctx, fileChangeObserverKey{}, begin)
}

// BeginFileChanges makes sure that the origins of files can be read. The
// operation may start only when they can. When it has ended, also with an
// error, it calls the returned function with what it did, folders before what
// they hold.
func BeginFileChanges(ctx context.Context) (func(...FileChange), error) {
	if begin, ok := ctx.Value(fileChangeObserverKey{}).(func() (func(...FileChange), error)); ok {
		return begin()
	}
	return func(...FileChange) {}, nil
}

// RecordedOrigins is what earlier commands recorded about where files came from.
type RecordedOrigins interface {
	// Of returns the outside addresses that a file came from.
	Of(path string) []string
	// Within lists the files and folders inside a folder that were recorded by
	// themselves, by their path in that folder.
	Within(folder string) []FileOrigin
}

// LedgerOrigins reads the origins that a ledger holds.
type LedgerOrigins struct {
	Ledger Ledger
	Roots  CitationRoots
}

func (l LedgerOrigins) Of(path string) []string {
	return ExternalCustodyURLs(l.Ledger, []string{CustodyKey(l.Roots, path)})
}

func (l LedgerOrigins) Within(folder string) []FileOrigin {
	prefix := CustodyKey(l.Roots, folder) + "/"
	var origins []FileOrigin
	for key := range l.Ledger.ByPath {
		inside, ok := strings.CutPrefix(key, prefix)
		if !ok {
			continue
		}
		file, isFile := l.Ledger.latestCustody(key, false)
		tree, isFolder := l.Ledger.latestCustody(key, true)
		if isFile || isFolder {
			origins = append(origins, FileOrigin{
				Path: inside, Folder: isFolder && (!isFile || tree.Custody.Seq > file.Custody.Seq),
				URLs: ExternalCustodyURLs(l.Ledger, []string{key}),
			})
		}
	}
	return origins
}
