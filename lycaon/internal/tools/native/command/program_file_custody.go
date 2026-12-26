package command

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"sync"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func (r *programRun) lookupCustodyURLs(ctx context.Context, normPaths []string) ([]string, error) {
	if len(normPaths) == 0 {
		return nil, nil
	}
	stored, _, err := r.storedCustody(ctx)
	if err != nil {
		return nil, err
	}
	return r.provenance.origins.ofAll(normPaths, stored), nil
}

// storedCustody reads what the session and its chat have recorded about files.
// After the initial pre-effect read, it checks each session's latest ledger
// version and reloads the full custody map only when new records were written.
func (r *programRun) storedCustody(ctx context.Context) (evidence.RecordedOrigins, map[string]int, error) {
	r.provenance.storedMu.Lock()
	defer r.provenance.storedMu.Unlock()
	if r.provenance.stored != nil && r.custody != nil {
		unchanged, err := r.custodyVersionsMatchLocked(ctx)
		if err != nil {
			return nil, nil, err
		}
		if unchanged {
			return r.provenance.stored, maps.Clone(r.provenance.storedSeqs), nil
		}
	}
	stored, versions, seqs, err := r.readStoredCustody(ctx, r.custody)
	if err != nil {
		return nil, nil, err
	}
	r.provenance.stored = stored
	r.provenance.storedVersions = versions
	r.provenance.storedSeqs = seqs
	return stored, maps.Clone(seqs), nil
}

func (r *programRun) custodySessionIDs() []string {
	var ids []string
	for _, id := range slices.Compact([]string{r.tc.Identity.SessionID, r.tc.ChatSessionID()}) {
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func (r *programRun) custodyVersionsMatchLocked(ctx context.Context) (bool, error) {
	ids := r.custodySessionIDs()
	if len(ids) == 0 {
		return true, nil
	}
	if len(r.provenance.storedVersions) != len(ids) {
		return false, nil
	}
	for _, id := range ids {
		ver, err := r.custody.EvidenceVersion(ctx, id)
		if err != nil {
			return false, err
		}
		prev, ok := r.provenance.storedVersions[id]
		if !ok || ver.HasStaged || prev.HasStaged || prev.MaxCustodySeq != ver.MaxCustodySeq {
			return false, nil
		}
	}
	return true, nil
}

func (r *programRun) storedCustodyFrom(ctx context.Context, store programCustodyReader) (evidence.RecordedOrigins, map[string]int, error) {
	stored, _, seqs, err := r.readStoredCustody(ctx, store)
	return stored, seqs, err
}

func (r *programRun) readStoredCustody(ctx context.Context, store programCustodyReader) (evidence.RecordedOrigins, map[string]evidence.CustodyVersion, map[string]int, error) {
	var stored sessionOrigins
	ids := r.custodySessionIDs()
	if store == nil || len(ids) == 0 {
		return stored, nil, nil, nil
	}
	versions := make(map[string]evidence.CustodyVersion, len(ids))
	seqs := make(map[string]int, len(ids))
	for _, id := range ids {
		// Read the version before loading the ledger so a concurrent write
		// during the load leaves an older version cached and triggers a
		// refresh on the next check.
		ver, err := store.EvidenceVersion(ctx, id)
		if err != nil {
			return nil, nil, nil, err
		}
		versions[id] = ver
		origins, err := store.ExternalCustody(ctx, id, r.projectDir())
		if err != nil {
			return nil, nil, nil, err
		}
		seqs[id] = origins.MaxCustodySeq()
		stored = append(stored, origins)
	}
	return stored, versions, seqs, nil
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

func (s sessionOrigins) MaxCustodySeq() int {
	var maxSeq int
	for _, origins := range s {
		if seq := origins.MaxCustodySeq(); seq > maxSeq {
			maxSeq = seq
		}
	}
	return maxSeq
}

// fileChangeObserver follows the origin of files through one operation of a
// command. Content taken from a file carries the union of origins known before
// the operation and when it is recorded; a local ("no origin") replacement
// covers only what was known before the operation started.
func (r *programRun) fileChangeObserver(ctx context.Context, tracker *opProvenanceTracker) func() (func(...evidence.FileChange), error) {
	return sync.OnceValues(func() (func(...evidence.FileChange), error) {
		beforeStored, beforeSeqs, err := r.storedCustody(ctx)
		if err != nil {
			return nil, unreadableOrigins(ctx, err)
		}
		return func(changes ...evidence.FileChange) {
			if len(changes) == 0 {
				return
			}
			afterStored, _, err := r.storedCustody(context.WithoutCancel(ctx))
			if err != nil {
				r.recordCustodyError(err)
				return
			}
			combined := sessionOrigins{beforeStored, afterStored}
			for _, change := range changes {
				r.recordFileChange(change, tracker, combined, beforeSeqs)
			}
		}, nil
	})
}

type programFallbackRecorder interface {
	RecordProgramPublicationFallback(ctx context.Context, target evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) error
}

// unpackFilesObserver durably announces the exact target files an archive
// portion is about to write, along with each path's pre-unpack file metadata,
// so recovery only assigns the archive's origin to files that were actually
// created or changed.
func (r *programRun) unpackFilesObserver(ctx context.Context) func(archivePath string, targetPaths []string) error {
	return func(archivePath string, targetPaths []string) error {
		if r.provenance.fallback == nil || r.root.Identity.ProgramID == "" || len(targetPaths) == 0 {
			return nil
		}
		stored, _, err := r.storedCustody(ctx)
		if err != nil {
			return unreadableOrigins(ctx, err)
		}
		urls := r.originsOfContent(evidence.FileChange{From: []string{archivePath}}, nil, stored)
		if len(urls) == 0 {
			return nil
		}
		announced := make([]evidence.AnnouncedUnpackFile, 0, len(targetPaths))
		for _, absPath := range targetPaths {
			norm := r.normalizeProvenancePath(absPath)
			if norm == "" {
				continue
			}
			item := evidence.AnnouncedUnpackFile{
				Path:    norm,
				AbsPath: absPath,
			}
			if info, statErr := os.Lstat(absPath); statErr == nil {
				item.PreExists = true
				item.PreSize = info.Size()
				item.PreModTimeUnixNano = info.ModTime().UnixNano()
				if dev, ino, ok := fspath.StatDevIno(info); ok {
					item.PreDevIno = strconv.FormatUint(dev, 10) + ":" + strconv.FormatUint(ino, 10)
				}
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return fmt.Errorf("stat unpack target %s: %w", norm, statErr)
			}
			announced = append(announced, item)
		}
		if len(announced) == 0 {
			return nil
		}
		return r.provenance.fallback.RecordProgramPublicationFallback(ctx, evidence.ProgramProvenanceTarget{
			SessionID:     r.tc.Identity.SessionID,
			ChatSessionID: r.tc.ChatSessionID(),
			ProjectDir:    r.projectDir(),
		}, evidence.ProgramHTTPProvenance{
			ProgramID:        r.root.Identity.ProgramID,
			ObservedURLs:     urls,
			UntrustedContent: true,
			Origins:          []evidence.FileOrigin{},
			AnnouncedFiles:   announced,
		})
	}
}

// unreadableOrigins refuses an operation before its first effect.
func unreadableOrigins(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return err
	}
	slog.ErrorContext(ctx, "the origins of files cannot be read", "error", err)
	return &toolrejection.ToolReject{Code: policycode.FileOriginUnreadable, BeforeEffect: true}
}

func (r *programRun) recordFileChange(change evidence.FileChange, tracker *opProvenanceTracker, stored evidence.RecordedOrigins, seqs map[string]int) {
	origins := &r.provenance.origins
	path := r.normalizeProvenancePath(change.Path)
	switch change.Kind {
	case evidence.FileWritten:
		if urls := r.originsOfContent(change, tracker, stored); !slices.Equal(origins.of(path, stored), urls) {
			origins.replaceAt(path, urls, change.Folder, seqs)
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
		if len(change.From) > 0 {
			origins.move(r.normalizeProvenancePath(change.From[0]), path, change.Folder, stored, seqs)
		}
	case evidence.FileRemoved:
		origins.replaceAt(path, nil, change.Folder, seqs)
	}
}

func (r *programRun) originsOfContent(change evidence.FileChange, tracker *opProvenanceTracker, stored evidence.RecordedOrigins) []string {
	var urls []string
	if change.HasURLs {
		urls = appendUniqueProvenanceStrings(urls, change.URLs...)
	} else if change.Program {
		urls = appendUniqueProvenanceStrings(urls, tracker.contentOrigins()...)
	}
	for _, path := range change.From {
		urls = appendUniqueProvenanceStrings(urls, r.provenance.origins.of(r.normalizeProvenancePath(path), stored)...)
		if content, err := filepath.EvalSymlinks(path); err == nil && content != path {
			urls = appendUniqueProvenanceStrings(urls, r.provenance.origins.of(r.normalizeProvenancePath(content), stored)...)
		}
	}
	return urls
}

// fileOrigins is what one program changed about where files came from.
type fileOrigins struct {
	mu      sync.Mutex
	entries originEntries
}

// originEntry holds for one file, or for a folder and everything in it that
// has no nearer entry.
type originEntry struct {
	urls         []string // empty when the content did not come from outside
	folder       bool
	joined       bool // the content joined what was there, so the stored origin holds too
	observedSeqs map[string]int
}

type originEntries map[string]originEntry

func (e originEntries) nearest(file string) (originEntry, bool) {
	if entry, ok := e[file]; ok {
		return entry, true
	}
	return e.folderAbove(file)
}

func (e originEntries) folderAbove(file string) (originEntry, bool) {
	for dir := evidence.FolderOfKey(file); dir != ""; dir = evidence.FolderOfKey(dir) {
		if entry := e[dir]; entry.folder {
			return entry, true
		}
	}
	return originEntry{}, false
}

// of is the origin of a file after what the program did to it.
func (o *fileOrigins) of(file string, stored evidence.RecordedOrigins) []string {
	if file == "" {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.entries.of(file, stored)
}

func (o *fileOrigins) ofAll(files []string, stored evidence.RecordedOrigins) []string {
	var urls []string
	for _, file := range files {
		urls = appendUniqueProvenanceStrings(urls, o.of(file, stored)...)
	}
	return urls
}

func (e originEntries) of(file string, stored evidence.RecordedOrigins) []string {
	entry, changed := e.nearest(file)
	if changed && !entry.joined {
		return slices.Clone(entry.urls)
	}
	return appendUniqueProvenanceStrings(stored.Of(file), entry.urls...)
}

// within lists what is recorded by itself inside a folder, each folder before
// what it holds. Paths are those inside the folder.
func (o *fileOrigins) within(folder string, stored evidence.RecordedOrigins) []evidence.FileOrigin {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.entries.within(folder, stored)
}

func (e originEntries) within(folder string, stored evidence.RecordedOrigins) []evidence.FileOrigin {
	inside := map[string]bool{}
	for _, origin := range stored.Within(folder) {
		inside[origin.Path] = inside[origin.Path] || origin.Folder
	}
	for file, entry := range e {
		if name, ok := evidence.KeyInFolder(folder, file); ok {
			inside[name] = entry.folder
		}
	}
	origins := make([]evidence.FileOrigin, 0, len(inside))
	for _, name := range slices.Sorted(maps.Keys(inside)) {
		origins = append(origins, evidence.FileOrigin{Path: name, Folder: inside[name], URLs: e.of(path.Join(folder, name), stored)})
	}
	return origins
}

// add records outside content that a file or folder received.
func (o *fileOrigins) add(file string, urls []string, folder bool) {
	if file == "" || len(urls) == 0 {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	entry, known := o.entries[file]
	if !known {
		above, changed := o.entries.folderAbove(file)
		entry = originEntry{urls: above.urls, folder: folder, joined: !changed || above.joined}
	}
	entry.urls = appendUniqueProvenanceStrings(slices.Clone(entry.urls), urls...)
	o.setLocked(file, entry)
}

// replace gives a file or folder the origin of its new content alone. Without
// addresses it has none.
func (o *fileOrigins) replace(file string, urls []string, folder bool) {
	o.replaceAt(file, urls, folder, nil)
}

func (o *fileOrigins) replaceAt(file string, urls []string, folder bool, seqs map[string]int) {
	if file == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.replaceLocked(file, urls, folder, seqs)
}

func (o *fileOrigins) replaceLocked(file string, urls []string, folder bool, seqs map[string]int) {
	if folder {
		maps.DeleteFunc(o.entries, func(other string, _ originEntry) bool {
			_, inside := evidence.KeyInFolder(file, other)
			return inside
		})
	}
	o.setLocked(file, originEntry{urls: slices.Clone(urls), folder: folder, observedSeqs: maps.Clone(seqs)})
}

// move takes the origin of a file or folder, and of everything in it, to
// another place, and leaves none behind.
func (o *fileOrigins) move(from, to string, folder bool, stored evidence.RecordedOrigins, seqs map[string]int) {
	if from == "" || to == "" || from == to {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	urls := o.entries.of(from, stored)
	var inside []evidence.FileOrigin
	if folder {
		inside = o.entries.within(from, stored)
	}
	o.replaceLocked(from, nil, folder, seqs)
	o.replaceLocked(to, urls, folder, seqs)
	for _, origin := range inside {
		if file := path.Join(to, origin.Path); !slices.Equal(o.entries.of(file, stored), origin.URLs) {
			o.replaceLocked(file, origin.URLs, origin.Folder, seqs)
		}
	}
}

func (o *fileOrigins) setLocked(file string, entry originEntry) {
	if o.entries == nil {
		o.entries = originEntries{}
	}
	o.entries[file] = entry
}

// changes lists the origins to record. One without an address is listed only
// when a reader would otherwise find the origin of earlier content or of a
// folder above.
func (o *fileOrigins) changes(readStored func() (evidence.RecordedOrigins, error)) ([]evidence.FileOrigin, error) {
	o.mu.Lock()
	entries := maps.Clone(o.entries)
	o.mu.Unlock()
	origins := make([]evidence.FileOrigin, 0, len(entries))
	if len(entries) == 0 {
		return origins, nil
	}
	stored, err := readStored()
	if err != nil {
		return nil, err
	}
	for _, file := range slices.Sorted(maps.Keys(entries)) {
		entry := entries[file]
		urls := entries.of(file, stored)
		if len(urls) == 0 && !entries.hidesOrigin(file, stored) {
			continue
		}
		origin := evidence.FileOrigin{Path: file, Folder: entry.folder, URLs: append([]string{}, urls...)}
		if len(urls) == 0 && len(entry.observedSeqs) > 0 {
			origin.ObservedCustodySeqs = maps.Clone(entry.observedSeqs)
		}
		origins = append(origins, origin)
		if !entry.folder || !entry.joined {
			continue
		}
		// The new record of the folder would hide what was stored about its files.
		for _, inside := range stored.Within(file) {
			name := path.Join(file, inside.Path)
			if _, own := entries[name]; own {
				continue
			}
			if nearest, _ := entries.nearest(name); nearest.joined {
				origins = append(origins, evidence.FileOrigin{Path: name, Folder: inside.Folder, URLs: append([]string{}, entries.of(name, stored)...)})
			}
		}
	}
	return origins, nil
}

// hidesOrigin reports whether a reader would find an origin at a path, or in
// the folder there, without the path's own entry.
func (e originEntries) hidesOrigin(file string, stored evidence.RecordedOrigins) bool {
	above, changed := e.folderAbove(file)
	if len(above.urls) > 0 {
		return true
	}
	if changed && !above.joined {
		return false
	}
	return len(stored.Of(file)) > 0 || e[file].folder &&
		slices.ContainsFunc(stored.Within(file), func(origin evidence.FileOrigin) bool { return len(origin.URLs) > 0 })
}
