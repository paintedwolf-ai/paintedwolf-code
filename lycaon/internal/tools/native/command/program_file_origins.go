package command

import (
	"maps"
	"path"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/evidence"
)

// fileOrigins is what one program changed about where files came from.
type fileOrigins struct {
	mu      sync.Mutex
	entries originEntries
}

// originEntry holds for one file, or for a folder and everything in it that
// has no nearer entry.
type originEntry struct {
	urls   []string // empty when the content did not come from outside
	folder bool
	joined bool // the content joined what was there, so the stored origin holds too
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
	if file == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.replaceLocked(file, urls, folder)
}

func (o *fileOrigins) replaceLocked(file string, urls []string, folder bool) {
	if folder {
		maps.DeleteFunc(o.entries, func(other string, _ originEntry) bool {
			_, inside := evidence.KeyInFolder(file, other)
			return inside
		})
	}
	o.setLocked(file, originEntry{urls: slices.Clone(urls), folder: folder})
}

// move takes the origin of a file or folder, and of everything in it, to
// another place, and leaves none behind.
func (o *fileOrigins) move(from, to string, folder bool, stored evidence.RecordedOrigins) {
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
	o.replaceLocked(from, nil, folder)
	o.replaceLocked(to, urls, folder)
	for _, origin := range inside {
		if file := path.Join(to, origin.Path); !slices.Equal(o.entries.of(file, stored), origin.URLs) {
			o.replaceLocked(file, origin.URLs, origin.Folder)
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
		origins = append(origins, evidence.FileOrigin{Path: file, Folder: entry.folder, URLs: append([]string{}, urls...)})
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
