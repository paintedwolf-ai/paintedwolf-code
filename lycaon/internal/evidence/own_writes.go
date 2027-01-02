package evidence

import (
	"maps"
	"slices"
	"strings"
)

// SetOwnWrites records the digests of the contents that the session's own recorded
// writes left at each display path. They let a citation of the file be checked
// against the file itself. They are no observation and mint no handle.
func (ev *Ledger) SetOwnWrites(digests map[string][]string) { ev.ownWrites = digests }

// KeepOwnWrites gives a selection of another ledger's records that ledger's own writes.
func (ev *Ledger) KeepOwnWrites(from Ledger) { ev.ownWrites = from.ownWrites }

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
