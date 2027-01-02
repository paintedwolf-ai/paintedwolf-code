package command

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func (r *programRun) lookupCustody(ctx context.Context, files []evidence.OriginFile) (evidence.ExternalContent, error) {
	if len(files) == 0 {
		return evidence.ExternalContent{}, nil
	}
	stored, _, err := r.storedCustody(ctx)
	if err != nil {
		return evidence.ExternalContent{}, err
	}
	return r.provenance.origins.ofAll(files, stored), nil
}

// externalReadableOrigins returns the external origins of held files an
// external process launched in cwd can read. The host does not observe
// individual file opens inside an external process or its children, so any
// held external content in its readable folders travels with what it writes.
func (r *programRun) externalReadableOrigins(ctx context.Context, cwd string) evidence.ExternalContent {
	if r == nil {
		return evidence.ExternalContent{}
	}
	stored, _, err := r.storedCustody(ctx)
	if err != nil {
		return unreadOrigin
	}
	var folders []evidence.OriginFile
	addFolder := func(f evidence.OriginFile) {
		if f.Named() && !slices.Contains(folders, f) {
			folders = append(folders, f)
		}
	}
	for _, root := range r.tc.Source.Roots {
		if root.ID != "" {
			addFolder(evidence.FileInRoot(root.ID, "."))
		}
	}
	if cwd != "" {
		addFolder(r.originFile(cwd))
	}
	if r.tc.Host.SessionScratchDir != "" {
		addFolder(r.sessionFile("@scratch"))
	}
	if r.tc.Host.SessionOutputDir != "" {
		addFolder(r.sessionFile("@output"))
	}
	var content evidence.ExternalContent
	for _, folder := range folders {
		content.Add(r.provenance.origins.of(folder, stored))
		for _, origin := range r.provenance.origins.within(folder, stored) {
			if origin.IsExternal() {
				content.Add(origin.Content())
			}
		}
	}
	return content
}

// loadedCustody is the record as it was last read, without asking for newer ones.
func (r *programRun) loadedCustody(ctx context.Context) (evidence.RecordedOrigins, error) {
	r.provenance.storedMu.Lock()
	stored := r.provenance.stored
	r.provenance.storedMu.Unlock()
	if stored != nil {
		return stored, nil
	}
	stored, _, err := r.storedCustody(ctx)
	return stored, err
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
		ver, err := r.custody.EvidenceVersion(ctx, id, r.writeID())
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
		ver, err := store.EvidenceVersion(ctx, id, r.writeID())
		if err != nil {
			return nil, nil, nil, err
		}
		versions[id] = ver
		origins, err := store.ExternalCustody(ctx, id, r.writeID())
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

func (s sessionOrigins) Of(file evidence.OriginFile, covered map[string]int) evidence.ExternalContent {
	var content evidence.ExternalContent
	for _, origins := range s {
		content.Add(origins.Of(file, covered))
	}
	return content
}

func (s sessionOrigins) Within(folder evidence.OriginFile) []evidence.FileOrigin {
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
func (r *programRun) fileChangeObserver(ctx context.Context, tracker *opProvenanceTracker) func(...evidence.FileChange) (func(...evidence.FileChange), error) {
	return func(writes ...evidence.FileChange) (func(...evidence.FileChange), error) {
		beforeStored, beforeSeqs, err := r.captureBeforeCustody(ctx, tracker)
		if err != nil {
			return nil, unreadableOrigins(ctx, err)
		}
		if err := r.announceWrites(ctx, tracker, beforeStored, writes); err != nil {
			return nil, err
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
	}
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
		content := r.originsOfContent(evidence.FileChange{From: []string{archivePath}}, nil, stored)
		if !content.Held {
			return nil
		}
		announced := make([]evidence.AnnouncedUnpackFile, 0, len(targetPaths))
		for _, absPath := range targetPaths {
			file := r.originFile(absPath)
			if !file.Named() {
				continue
			}
			item := evidence.AnnouncedUnpackFile{
				File:    file,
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
				return fmt.Errorf("stat unpack target %s: %w", file, statErr)
			}
			announced = append(announced, item)
		}
		if len(announced) == 0 {
			return nil
		}
		return r.provenance.fallback.RecordProgramPublicationFallback(ctx, evidence.ProgramProvenanceTarget{
			SessionID:     r.tc.Identity.SessionID,
			ChatSessionID: r.tc.ChatSessionID(),
		}, evidence.ProgramHTTPProvenance{
			ProgramID:        r.root.Identity.ProgramID,
			ObservedURLs:     content.URLs,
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
	path := r.originFile(change.Path)
	switch change.Kind {
	case evidence.FileWritten:
		// A second download from the same source still needs its own
		// record. An overlapping local write may clear the first one.
		if content := r.originsOfContent(change, tracker, stored); content.Held || origins.of(path, stored).Held {
			origins.replaceAt(path, content, change.Folder, seqs)
		}
	case evidence.FileJoined:
		content := r.originsOfContent(change, tracker, stored)
		for _, from := range change.From {
			for _, inside := range origins.within(r.originFile(from), stored) {
				content.Add(inside.Content())
			}
		}
		origins.add(path, content, change.Folder)
	case evidence.FileMoved:
		if len(change.From) > 0 {
			origins.move(r.originFile(change.From[0]), path, change.Folder, stored, seqs)
		}
	case evidence.FileRemoved:
		origins.replaceAt(path, evidence.ExternalContent{}, change.Folder, seqs)
	}
}

func (r *programRun) originsOfContent(change evidence.FileChange, tracker *opProvenanceTracker, stored evidence.RecordedOrigins) evidence.ExternalContent {
	var content evidence.ExternalContent
	if change.HasURLs {
		content.Add(evidence.ExternalContent{Held: change.External || len(change.URLs) > 0, URLs: change.URLs})
	} else if change.Program {
		content.Add(tracker.contentOrigins())
	}
	for _, path := range change.From {
		content.Add(r.provenance.origins.of(r.originFile(path), stored))
		if target, err := filepath.EvalSymlinks(path); err == nil && target != path {
			content.Add(r.provenance.origins.of(r.originFile(target), stored))
		}
	}
	return content
}

// fileOrigins is what one program changed about where files came from.
type fileOrigins struct {
	mu      sync.Mutex
	entries originEntries
}

// originEntry holds for one file, or for a folder and everything in it that
// has no nearer entry.
type originEntry struct {
	content      evidence.ExternalContent // !Held when the content did not come from outside
	folder       bool
	joined       bool // the content joined what was there, so the stored origin holds too
	observedSeqs map[string]int
}

type originEntries map[evidence.OriginFile]originEntry

func (e originEntries) nearest(file evidence.OriginFile) (originEntry, bool) {
	if entry, ok := e[file]; ok {
		return entry, true
	}
	return e.folderAbove(file)
}

func (e originEntries) folderAbove(file evidence.OriginFile) (originEntry, bool) {
	for dir := file.Folder(); dir.Named(); dir = dir.Folder() {
		if entry := e[dir]; entry.folder {
			return entry, true
		}
	}
	return originEntry{}, false
}

// of is the origin of a file after what the program did to it.
func (o *fileOrigins) of(file evidence.OriginFile, stored evidence.RecordedOrigins) evidence.ExternalContent {
	if !file.Named() {
		return evidence.ExternalContent{}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.entries.of(file, stored)
}

func (o *fileOrigins) ofAll(files []evidence.OriginFile, stored evidence.RecordedOrigins) evidence.ExternalContent {
	var content evidence.ExternalContent
	for _, file := range files {
		content.Add(o.of(file, stored))
	}
	return content
}

func (e originEntries) of(file evidence.OriginFile, stored evidence.RecordedOrigins) evidence.ExternalContent {
	entry, changed := e.nearest(file)
	if changed && !entry.joined && len(entry.observedSeqs) == 0 {
		return entry.content.Clone()
	}
	content := stored.Of(file, entry.observedSeqs).Clone()
	content.Add(entry.content)
	return content
}

// within lists what is recorded by itself inside a folder, each folder before
// what it holds.
func (o *fileOrigins) within(folder evidence.OriginFile, stored evidence.RecordedOrigins) []evidence.FileOrigin {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.entries.within(folder, stored)
}

func (e originEntries) within(folder evidence.OriginFile, stored evidence.RecordedOrigins) []evidence.FileOrigin {
	inside := map[evidence.OriginFile]bool{}
	for _, origin := range stored.Within(folder) {
		inside[origin.File] = inside[origin.File] || origin.Folder
	}
	for file, entry := range e {
		if _, ok := file.PathIn(folder); ok {
			inside[file] = entry.folder
		}
	}
	origins := make([]evidence.FileOrigin, 0, len(inside))
	for _, file := range sortedFiles(maps.Keys(inside)) {
		content := e.of(file, stored)
		origins = append(origins, evidence.FileOrigin{File: file, Folder: inside[file], External: content.Held, URLs: content.URLs})
	}
	return origins
}

// add records outside content that a file or folder received.
func (o *fileOrigins) add(file evidence.OriginFile, content evidence.ExternalContent, folder bool) {
	if !file.Named() || !content.Held {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	entry, known := o.entries[file]
	if !known {
		above, changed := o.entries.folderAbove(file)
		entry = originEntry{content: above.content.Clone(), folder: folder, joined: !changed || above.joined, observedSeqs: above.observedSeqs}
	} else {
		entry.content = entry.content.Clone()
	}
	entry.content.Add(content)
	o.setLocked(file, entry)
}

// replaceAt gives a file or folder the origin of its new content alone,
// bounded by the custody sequence numbers observed before the write.
func (o *fileOrigins) replaceAt(file evidence.OriginFile, content evidence.ExternalContent, folder bool, seqs map[string]int) {
	if !file.Named() {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.replaceLocked(file, content, folder, seqs)
}

func (o *fileOrigins) replaceLocked(file evidence.OriginFile, content evidence.ExternalContent, folder bool, seqs map[string]int) {
	if folder {
		maps.DeleteFunc(o.entries, func(other evidence.OriginFile, _ originEntry) bool {
			_, inside := other.PathIn(file)
			return inside
		})
	}
	o.setLocked(file, originEntry{content: content.Clone(), folder: folder, observedSeqs: maps.Clone(seqs)})
}

// move takes the origin of a file or folder, and of everything in it, to
// another place, and leaves none behind.
func (o *fileOrigins) move(from, to evidence.OriginFile, folder bool, stored evidence.RecordedOrigins, seqs map[string]int) {
	if !from.Named() || !to.Named() || from == to {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	content := o.entries.of(from, stored)
	var inside []evidence.FileOrigin
	if folder {
		inside = o.entries.within(from, stored)
	}
	o.replaceLocked(from, evidence.ExternalContent{}, folder, seqs)
	o.replaceLocked(to, content, folder, seqs)
	for _, origin := range inside {
		rel, _ := origin.File.PathIn(from)
		if file := to.Join(rel); !o.entries.of(file, stored).Equal(origin.Content()) {
			o.replaceLocked(file, origin.Content(), origin.Folder, seqs)
		}
	}
}

func (o *fileOrigins) setLocked(file evidence.OriginFile, entry originEntry) {
	if o.entries == nil {
		o.entries = originEntries{}
	}
	o.entries[file] = entry
}

// changes lists the origins to record. A local replacement (not from outside)
// is listed only when a reader would otherwise find the origin of earlier
// content or of a folder above.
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
	for _, file := range sortedFiles(maps.Keys(entries)) {
		entry := entries[file]
		// A replacement records only its own content. Concurrent origins
		// remain visible independently and pending writes can still fail.
		content := entry.content
		if entry.joined {
			content = entries.of(file, stored)
		}
		if !content.Held && !entries.hidesOrigin(file, stored) {
			continue
		}
		origin := evidence.FileOrigin{File: file, Folder: entry.folder, External: content.Held, URLs: append([]string{}, content.URLs...)}
		if len(entry.observedSeqs) > 0 {
			origin.ObservedCustodySeqs = maps.Clone(entry.observedSeqs)
		}
		origins = append(origins, origin)
		if !entry.folder || !entry.joined {
			continue
		}
		// The new record of the folder would hide what was stored about its files.
		for _, inside := range stored.Within(file) {
			if _, own := entries[inside.File]; own {
				continue
			}
			if nearest, _ := entries.nearest(inside.File); nearest.joined {
				ic := entries.of(inside.File, stored)
				inside.External, inside.URLs = ic.Held, append([]string{}, ic.URLs...)
				origins = append(origins, inside)
			}
		}
	}
	return origins, nil
}

// sortedFiles puts each folder before what it holds.
func sortedFiles(files iter.Seq[evidence.OriginFile]) []evidence.OriginFile {
	return slices.SortedFunc(files, func(a, b evidence.OriginFile) int {
		return cmp.Or(cmp.Compare(a.RootID(), b.RootID()), cmp.Compare(a.String(), b.String()))
	})
}

// hidesOrigin reports whether a reader would find an origin at a path, or in
// the folder there, without the path's own entry.
func (e originEntries) hidesOrigin(file evidence.OriginFile, stored evidence.RecordedOrigins) bool {
	above, changed := e.folderAbove(file)
	if above.content.Held {
		return true
	}
	if changed && !above.joined {
		return false
	}
	return stored.Of(file, nil).Held || e[file].folder &&
		slices.ContainsFunc(stored.Within(file), func(origin evidence.FileOrigin) bool { return origin.IsExternal() })
}

// announceWrites records the outside content a publication can introduce.
// A stopped move can leave either copy, so recovery never clears the source.
func (r *programRun) announceWrites(ctx context.Context, tracker *opProvenanceTracker, stored evidence.RecordedOrigins, writes []evidence.FileChange) error {
	var origins []evidence.FileOrigin
	for _, change := range writes {
		dest := r.originFile(change.Path)
		content := r.originsOfContent(change, tracker, stored)
		if content.Held {
			origins = append(origins, evidence.FileOrigin{File: dest, Folder: change.Folder, External: true, URLs: append([]string{}, content.URLs...)})
		}
		if change.Kind == evidence.FileMoved && change.Folder && len(change.From) == 1 {
			from := r.originFile(change.From[0])
			for _, child := range r.provenance.origins.within(from, stored) {
				if child.IsExternal() {
					rel, _ := child.File.PathIn(from)
					child.File = dest.Join(rel)
					child.URLs = append([]string{}, child.URLs...)
					origins = append(origins, child)
				}
			}
		}
	}
	pending := r.unannouncedOrigins(origins)
	if len(pending) == 0 {
		return nil
	}
	if err := r.journalOrigins(ctx, pending); err != nil {
		return err
	}
	r.markAnnouncedOrigins(pending)
	return nil
}

func (r *programRun) unannouncedOrigins(origins []evidence.FileOrigin) []evidence.FileOrigin {
	if len(origins) == 0 {
		return nil
	}
	r.provenance.announcedMu.Lock()
	defer r.provenance.announcedMu.Unlock()
	var pending []evidence.FileOrigin
	for _, origin := range origins {
		key := announcedOriginKey{file: origin.File, folder: origin.Folder}
		if prev, ok := r.provenance.announced[key]; ok && externalContentCovers(prev, origin.Content()) {
			continue
		}
		pending = append(pending, origin)
	}
	return pending
}

func (r *programRun) markAnnouncedOrigins(origins []evidence.FileOrigin) {
	r.provenance.announcedMu.Lock()
	defer r.provenance.announcedMu.Unlock()
	if r.provenance.announced == nil {
		r.provenance.announced = make(map[announcedOriginKey]evidence.ExternalContent, len(origins))
	}
	for _, origin := range origins {
		key := announcedOriginKey{file: origin.File, folder: origin.Folder}
		cur := r.provenance.announced[key]
		cur.Add(origin.Content())
		r.provenance.announced[key] = cur
	}
}

func externalContentCovers(have, want evidence.ExternalContent) bool {
	if !want.Held {
		return true
	}
	if !have.Held {
		return false
	}
	for _, u := range want.URLs {
		if !slices.Contains(have.URLs, u) {
			return false
		}
	}
	return true
}

func (r *programRun) journalOrigins(ctx context.Context, origins []evidence.FileOrigin) error {
	if len(origins) == 0 || r.provenance.fallback == nil {
		return nil
	}
	prov := evidence.ProgramHTTPProvenance{
		ProgramID: r.root.Identity.ProgramID, DirectWriteID: r.provenance.directWriteID, Origins: origins,
	}
	if prov.DirectWriteID != "" {
		prov.Tool = "python"
	}
	return r.provenance.fallback.RecordProgramPublicationFallback(ctx, evidence.ProgramProvenanceTarget{
		SessionID: r.tc.Identity.SessionID, ChatSessionID: r.tc.ChatSessionID(),
	}, prov)
}

func (r *programRun) writeID() string {
	if r.provenance.directWriteID != "" {
		return r.provenance.directWriteID
	}
	return r.root.Identity.ProgramID
}
