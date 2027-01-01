package sourcesnapshot

import (
	"context"
	"database/sql"
	"errors"
	"sort"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/scopedstore"
)

// surveyBaseChunks bounds the chunks of an earlier manifest held in memory. A
// walk meets the files of one folder together, which a few chunks hold.
const surveyBaseChunks = 64

// surveyBase is an earlier manifest of the surveyed root. A survey writes only
// the entries that differ from it and marks the others as kept, so an unchanged
// tree costs the store no write. An entry neither kept nor written is gone.
type surveyBase struct {
	store  *Store
	layout []manifestChunk
	// kept has one bit for each entry of each chunk.
	kept   [][]uint64
	counts []int64
	chunks *scopedstore.LRU[[]Entry]
}

func (s *Store) newSurveyBase(ctx context.Context, manifest string) (*surveyBase, error) {
	out := &surveyBase{store: s, chunks: scopedstore.New[[]Entry](surveyBaseChunks)}
	if manifest == "" {
		return out, nil
	}
	layout, err := s.manifestLayout(ctx, manifest)
	if err != nil {
		return nil, err
	}
	out.layout, out.counts, out.kept = layout, make([]int64, len(layout)), make([][]uint64, len(layout))
	for i, chunk := range layout {
		out.kept[i] = make([]uint64, (chunk.entryCount+63)/64)
	}
	return out, nil
}

// latestManifest names what the head of these roots records for root, or their
// newest snapshot when they have no head. It is empty when there is neither.
func (s *Store) latestManifest(ctx context.Context, roots []Root, root Root) (string, error) {
	key := rootsKey(roots)
	id, err := s.queries.GetSourceSnapshotHeadID(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		id, err = s.queries.GetNewestSourceSnapshotID(ctx, key)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	rows, err := s.queries.ListSourceSnapshotRoots(ctx, id)
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		if row.RootPath == root.Path {
			return row.ManifestID, nil
		}
	}
	return "", nil
}

// heldBase reads the layout of a manifest that the caller pinned. One that a
// sweep removed first is no base.
func (s *Store) heldBase(ctx context.Context, manifest string) (*surveyBase, error) {
	if manifest != "" {
		if _, err := s.queries.GetSourceManifest(ctx, manifest); errors.Is(err, sql.ErrNoRows) {
			manifest = ""
		} else if err != nil {
			return nil, err
		}
	}
	return s.newSurveyBase(ctx, manifest)
}

func (b *surveyBase) entries(ctx context.Context, chunk int) ([]Entry, error) {
	id := b.layout[chunk].id
	if held, ok := b.chunks.Load(id); ok {
		return held, nil
	}
	entries, err := b.store.chunkEntries(ctx, id, "")
	if err == nil {
		b.chunks.Store(id, entries)
	}
	return entries, err
}

// chunkOf returns the chunk whose range holds path, or -1.
func (b *surveyBase) chunkOf(path string) int {
	return sort.Search(len(b.layout), func(i int) bool { return b.layout[i].firstPath > path }) - 1
}

func (b *surveyBase) find(ctx context.Context, path string) (chunk, at int, entry Entry, found bool, err error) {
	chunk = b.chunkOf(path)
	if chunk < 0 {
		return 0, 0, Entry{}, false, nil
	}
	entries, err := b.entries(ctx, chunk)
	if err != nil {
		return 0, 0, Entry{}, false, err
	}
	at = sort.Search(len(entries), func(i int) bool { return entries[i].Path >= path })
	if at == len(entries) || entries[at].Path != path {
		return 0, 0, Entry{}, false, nil
	}
	return chunk, at, entries[at], true, nil
}

func (b *surveyBase) holdsAt(chunk, at int) bool {
	return b.kept[chunk][at/64]&(1<<(at%64)) != 0
}

func (b *surveyBase) mark(chunk, at int, kept bool) {
	if b.holdsAt(chunk, at) == kept {
		return
	}
	b.kept[chunk][at/64] ^= 1 << (at % 64)
	if kept {
		b.counts[chunk]++
	} else {
		b.counts[chunk]--
	}
}

// keep reports whether the base already records entry, and keeps it there.
func (b *surveyBase) keep(ctx context.Context, entry Entry) (bool, error) {
	entry.RootPath = ""
	chunk, at, held, found, err := b.find(ctx, entry.Path)
	if err != nil || !found {
		return false, err
	}
	b.mark(chunk, at, held == entry)
	return held == entry, nil
}

func (b *surveyBase) holds(ctx context.Context, path string) (bool, error) {
	chunk, at, _, found, err := b.find(ctx, path)
	return found && b.holdsAt(chunk, at), err
}

// whole reports whether every entry of a chunk is kept.
func (b *surveyBase) whole(chunk int) bool { return b.counts[chunk] == b.layout[chunk].entryCount }

// drop releases the kept entries at and below rel and returns their paths.
func (b *surveyBase) drop(ctx context.Context, rel string) ([]string, error) {
	var dropped []string
	_, end := pathBounds(rel)
	for chunk := max(b.chunkOf(rel), 0); chunk < len(b.layout) && b.layout[chunk].firstPath < end; chunk++ {
		if b.counts[chunk] == 0 {
			continue
		}
		entries, err := b.entries(ctx, chunk)
		if err != nil {
			return nil, err
		}
		for at, entry := range entries {
			if (entry.Path == rel || underDir(entry.Path, rel)) && b.holdsAt(chunk, at) {
				b.mark(chunk, at, false)
				dropped = append(dropped, entry.Path)
			}
		}
	}
	return dropped, nil
}

// stagedEntries reads one build's written entries in path order, a page at a time.
type stagedEntries struct {
	store *Store
	build string
	page  []db.ListSourceManifestStagingPageRow
	after string
	done  bool
}

// peek returns the next entry without passing it.
func (e *stagedEntries) peek(ctx context.Context) (Entry, bool, error) {
	if len(e.page) == 0 && !e.done {
		rows, err := e.store.queries.ListSourceManifestStagingPage(ctx, db.ListSourceManifestStagingPageParams{
			BuildID: e.build, After: e.after, PageSize: stagingPage,
		})
		if err != nil {
			return Entry{}, false, err
		}
		e.page, e.done = rows, len(rows) < stagingPage
		if len(rows) > 0 {
			e.after = rows[len(rows)-1].Path
		}
	}
	if len(e.page) == 0 {
		return Entry{}, false, nil
	}
	row := e.page[0]
	entry, err := entryFrom("", row.Path, row.Sha256, row.GitOid, row.Identity, row.Size, row.Mode, row.ModifiedNs)
	return entry, err == nil, err
}

func (e *stagedEntries) next() { e.page = e.page[1:] }

// buildFromSurvey merges what a survey wrote with what it kept. A base chunk
// kept whole is named again without being read.
func (b *manifestBuilder) buildFromSurvey(ctx context.Context, staged *stagedEntries, base *surveyBase) (rootManifest, error) {
	for i, chunk := range base.layout {
		// Written entries before the next chunk's first path belong to this one.
		before := func(path string) bool { return i == len(base.layout)-1 || path < base.layout[i+1].firstPath }
		next, ok, err := staged.peek(ctx)
		if err != nil {
			return rootManifest{}, err
		}
		if (!ok || !before(next.Path)) && base.whole(i) && b.aligned() {
			b.reuse(chunk)
			continue
		}
		entries, err := base.entries(ctx, i)
		if err != nil {
			return rootManifest{}, err
		}
		for at, entry := range entries {
			written, err := b.addStaged(ctx, staged, func(path string) bool { return path <= entry.Path })
			if err != nil {
				return rootManifest{}, err
			}
			if written == entry.Path || !base.holdsAt(i, at) {
				continue
			}
			if err := b.add(ctx, entry); err != nil {
				return rootManifest{}, err
			}
		}
		if _, err := b.addStaged(ctx, staged, before); err != nil {
			return rootManifest{}, err
		}
	}
	if _, err := b.addStaged(ctx, staged, func(string) bool { return true }); err != nil {
		return rootManifest{}, err
	}
	return b.finish(ctx)
}

// addStaged adds written entries while take accepts them and names the last one.
func (b *manifestBuilder) addStaged(ctx context.Context, staged *stagedEntries, take func(path string) bool) (string, error) {
	last := ""
	for {
		entry, ok, err := staged.peek(ctx)
		if err != nil || !ok || !take(entry.Path) {
			return last, err
		}
		if err := b.add(ctx, entry); err != nil {
			return last, err
		}
		staged.next()
		last = entry.Path
	}
}
