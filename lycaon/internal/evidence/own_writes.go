package evidence

import (
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
)

// SetOwnWrites records the digests of the contents that the session's own recorded
// writes left at each display path. They let a citation of the file be checked
// against the file itself. They are no observation and mint no handle. areas are the
// session's own folders, which hold those of its files that no attached folder does.
func (ev *Ledger) SetOwnWrites(digests map[string][]string, areas projectroot.SessionAreas) {
	ev.ownWrites, ev.ownAreas = digests, areas
}

// KeepOwnWrites gives a selection of another ledger's records that ledger's own writes.
func (ev *Ledger) KeepOwnWrites(from Ledger) {
	ev.ownWrites, ev.ownAreas = from.ownWrites, from.ownAreas
}

// WithOwnFolders adds the folders that hold the session's own files to roots.
func (ev Ledger) WithOwnFolders(roots CitationRoots) CitationRoots {
	if roots.Areas == (projectroot.SessionAreas{}) {
		roots.Areas = ev.ownAreas
	}
	return roots
}

// OwnAddress is the @scratch or @output address of a file in the session's own
// folders that is written by its absolute path.
func (ev Ledger) OwnAddress(path string) (string, bool) {
	return ev.ownAreas.DisplayAbs(NormalizeLedgerPath(path), "@")
}

// OwnWrite is the key and the stored digests of a file the session itself wrote.
// A path may be written by its final segments when one such file ends that way.
func OwnWrite(roots CitationRoots, ev Ledger, token string) (key string, digests []string, ok bool) {
	if key = LedgerPathKey(roots, token, ev.ownWrites); key == "" {
		matches := slices.DeleteFunc(slices.Collect(maps.Keys(ev.ownWrites)), func(path string) bool {
			return !pathEndsIn(path, NormalizeLedgerPath(token))
		})
		if len(matches) != 1 {
			return "", nil, false
		}
		key = matches[0]
	}
	return key, ev.ownWrites[key], true
}

// pathEndsIn reports whether token is path or its final segments. A token with
// neither a dot nor a slash is a bare word and ends no path.
func pathEndsIn(path, token string) bool {
	return !strings.HasPrefix(token, "@") && strings.ContainsAny(token, "./") && strings.Trim(token, "./") != "" &&
		(path == token || strings.HasSuffix(path, "/"+token))
}
