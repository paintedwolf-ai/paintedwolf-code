package evidence

import "context"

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
	// URLs, External, and HasURLs carry origins already captured when the content was written.
	URLs     []string
	External bool
	HasURLs  bool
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
type unpackFilesObserverKey struct{}
type contentOriginsReaderKey struct{}

// WithContentOriginsReader attaches a reader of the operation's current
// content origins so writers can snapshot them at the exact moment of writing.
func WithContentOriginsReader(ctx context.Context, read func() ExternalContent) context.Context {
	return context.WithValue(ctx, contentOriginsReaderKey{}, read)
}

// CurrentContentOrigins returns the origins known to the operation at this moment.
func CurrentContentOrigins(ctx context.Context) ExternalContent {
	if read, ok := ctx.Value(contentOriginsReaderKey{}).(func() ExternalContent); ok && read != nil {
		return read()
	}
	return ExternalContent{}
}

// WithFileChangeObserver attaches the recorder of file origins to ctx.
func WithFileChangeObserver(ctx context.Context, begin func() (func(...FileChange), error)) context.Context {
	return context.WithValue(ctx, fileChangeObserverKey{}, begin)
}

// WithUnpackFilesObserver attaches a pre-extraction hook to ctx that records
// durable per-file origin announcements before a batch of unpacked files is written.
func WithUnpackFilesObserver(ctx context.Context, onAnnounce func(archivePath string, targetAbsPaths []string) error) context.Context {
	return context.WithValue(ctx, unpackFilesObserverKey{}, onAnnounce)
}

// AnnounceUnpackFiles notifies the command runtime before writing a batch of
// files from an archive so an interruption before staging records origins only
// for the files that were actually created or replaced.
func AnnounceUnpackFiles(ctx context.Context, archivePath string, targetAbsPaths []string) error {
	if len(targetAbsPaths) == 0 {
		return nil
	}
	if onAnnounce, ok := ctx.Value(unpackFilesObserverKey{}).(func(archivePath string, targetAbsPaths []string) error); ok && onAnnounce != nil {
		return onAnnounce(archivePath, targetAbsPaths)
	}
	return nil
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

// CustodyVersion summarizes a session's custody ledger state in O(1) so
// callers can skip reloading the full ledger when nothing new has arrived.
type CustodyVersion struct {
	MaxCustodySeq int
	HasStaged     bool
}

// RecordedOrigins is what earlier commands recorded about where files came from.
type RecordedOrigins interface {
	// Of returns the outside content (held state and any addresses) that a file came from.
	Of(path string) ExternalContent
	// Within lists the files and folders inside a folder that were recorded by
	// themselves, by their path in that folder.
	Within(folder string) []FileOrigin
	// MaxCustodySeq returns the highest custody sequence number present in this
	// snapshot of the ledger.
	MaxCustodySeq() int
}

// LedgerOrigins reads the origins that a ledger holds.
type LedgerOrigins struct {
	Ledger Ledger
	Roots  CitationRoots
}

func (l LedgerOrigins) MaxCustodySeq() int {
	return l.Ledger.MaxCustodySeq()
}

func (l LedgerOrigins) Of(path string) ExternalContent {
	return ExternalCustody(l.Ledger, []string{CustodyKey(l.Roots, path)})
}

func (l LedgerOrigins) Within(folder string) []FileOrigin {
	folder = CustodyKey(l.Roots, folder)
	var origins []FileOrigin
	for key := range l.Ledger.ByPath {
		inside, ok := KeyInFolder(folder, key)
		if !ok {
			continue
		}
		file, isFile := l.Ledger.latestCustody(key, false)
		tree, isFolder := l.Ledger.latestCustody(key, true)
		if isFile || isFolder {
			content := ExternalCustody(l.Ledger, []string{key})
			origins = append(origins, FileOrigin{
				Path:     inside,
				Folder:   isFolder && (!isFile || tree.Custody.Seq > file.Custody.Seq),
				External: content.Held,
				URLs:     content.URLs,
			})
		}
	}
	return origins
}
