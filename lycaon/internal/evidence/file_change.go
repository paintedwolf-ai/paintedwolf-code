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
func WithFileChangeObserver(ctx context.Context, begin func(...FileChange) (func(...FileChange), error)) context.Context {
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

// BeginFileChanges records intended writes and checks their sources. The
// operation may start only when they can. When it has ended, also with an
// error, it calls the returned function with what it did, folders before what
// they hold.
func BeginFileChanges(ctx context.Context, writes ...FileChange) (func(...FileChange), error) {
	if begin, ok := ctx.Value(fileChangeObserverKey{}).(func(...FileChange) (func(...FileChange), error)); ok {
		return begin(writes...)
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
	// Of returns outside content beyond the last replacement in each session.
	Of(file OriginFile, covered map[string]int) ExternalContent
	// Within lists the files and folders inside a folder that were recorded by
	// themselves.
	Within(folder OriginFile) []FileOrigin
	// MaxCustodySeq returns the highest custody sequence number present in this
	// snapshot of the ledger.
	MaxCustodySeq() int
}

// LedgerOrigins reads the origins that a ledger holds.
type LedgerOrigins struct {
	SessionID string
	Ledger    Ledger
	Roots     CitationRoots
}

func (l LedgerOrigins) MaxCustodySeq() int {
	return l.Ledger.MaxCustodySeq()
}

func (l LedgerOrigins) Of(file OriginFile, covered map[string]int) ExternalContent {
	seq, ok := covered[l.SessionID]
	if !ok {
		seq = -1
	}
	return externalCustody(l.Ledger, []string{l.Roots.key(l.SessionID, file)}, seq)
}

func (l LedgerOrigins) Within(within OriginFile) []FileOrigin {
	folder := l.Roots.key(l.SessionID, within)
	var origins []FileOrigin
	for key, pending := range l.Ledger.pending {
		if _, known := l.Ledger.ByPath[key]; !known {
			if inside, ok := KeyInFolder(folder, key); ok {
				pending.File = within.Join(inside)
				origins = append(origins, pending)
			}
		}
	}
	for key := range l.Ledger.ByPath {
		inside, ok := KeyInFolder(folder, key)
		if !ok {
			continue
		}
		file, isFile := l.Ledger.latestCustody(key, false)
		tree, isFolder := l.Ledger.latestCustody(key, true)
		if isFile || isFolder || l.Ledger.pending[key].External {
			content := ExternalCustody(l.Ledger, []string{key})
			origins = append(origins, FileOrigin{
				File:     within.Join(inside),
				Folder:   l.Ledger.pending[key].Folder || isFolder && (!isFile || tree.Custody.Seq > file.Custody.Seq),
				External: content.Held,
				URLs:     content.URLs,
			})
		}
	}
	return origins
}

// IncludePending adds possible outside content without superseding any
// committed record or changing the sequence used by later replacements.
func (l *Ledger) IncludePending(roots CitationRoots, sessionID string, writes []FileOrigin) {
	for _, write := range writes {
		if !write.IsExternal() {
			continue
		}
		key := roots.key(sessionID, write.File)
		if l.pending == nil {
			l.pending = make(map[string]FileOrigin)
		}
		previous := l.pending[key]
		content := previous.Content()
		content.Add(write.Content())
		l.pending[key] = FileOrigin{External: true, Folder: previous.Folder || write.Folder, URLs: content.URLs}
	}
}
