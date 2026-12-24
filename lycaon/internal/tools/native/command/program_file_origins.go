package command

import (
	"maps"
	"path"
	"slices"
	"strings"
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
	for dir := path.Dir(file); dir != "." && dir != "/"; dir = path.Dir(dir) {
		if entry := e[dir]; entry.folder {
			return entry, true
		}
	}
	return originEntry{}, false
}

// of is the origin of a file after what the program did to it.
func (o *fileOrigins) of(file string, stored evidence.CustodyLookup) []string {
	if file == "" {
		return nil
	}
	o.mu.Lock()
	entry, changed := o.entries.nearest(file)
	urls := slices.Clone(entry.urls)
	o.mu.Unlock()
	if changed && !entry.joined {
		return urls
	}
	return appendUniqueProvenanceStrings(urls, stored(file)...)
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
		entry = originEntry{folder: folder, joined: !changed || above.joined}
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
	if folder {
		maps.DeleteFunc(o.entries, func(other string, _ originEntry) bool { return strings.HasPrefix(other, file+"/") })
	}
	o.setLocked(file, originEntry{urls: slices.Clone(urls), folder: folder})
}

func (o *fileOrigins) setLocked(file string, entry originEntry) {
	if o.entries == nil {
		o.entries = originEntries{}
	}
	o.entries[file] = entry
}

// changes lists the origins to record. A file without one is listed only when
// a reader would otherwise find the origin of its earlier content or its folder.
func (o *fileOrigins) changes(readStored func() (evidence.CustodyLookup, error)) ([]evidence.FileOrigin, error) {
	o.mu.Lock()
	entries := maps.Clone(o.entries)
	o.mu.Unlock()
	origins := make([]evidence.FileOrigin, 0, len(entries))
	var stored evidence.CustodyLookup
	for _, file := range slices.Sorted(maps.Keys(entries)) {
		entry := entries[file]
		if len(entry.urls) == 0 && !entry.folder {
			above, changed := entries.folderAbove(file)
			found := above.urls
			if !changed {
				if stored == nil {
					lookup, err := readStored()
					if err != nil {
						return nil, err
					}
					stored = lookup
				}
				found = stored(file)
			}
			if len(found) == 0 {
				continue
			}
		}
		origins = append(origins, evidence.FileOrigin{Path: file, Folder: entry.folder, URLs: append([]string{}, entry.urls...)})
	}
	return origins, nil
}
