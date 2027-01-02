package evidence

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// PathIdentity pairs an attached root with a root-relative path.
// Unrooted paths retain a normalized token and an empty RootID.
type PathIdentity struct {
	RootID   string
	ScopeRel string
}

// ResolvePathIdentity maps a model-visible token to its durable identity
// using the session-folder rule: @label/ tokens resolve to the named root,
// absolute paths to the most specific containing root, and bare tokens to
// the session's active root. Every spelling of a file in the session's own folders
// has its @scratch or @output address. Tokens that resolve under no attached root —
// including approved external roots — retain a normalized token and empty RootID.
func ResolvePathIdentity(roots CitationRoots, token string) PathIdentity {
	token = NormalizeLedgerPath(token)
	if token == "" || sandbox.HasParentTraversal(token) {
		return PathIdentity{}
	}
	if address, ok := roots.Areas.DisplayAbs(token, "@"); ok {
		return PathIdentity{ScopeRel: address}
	}
	if area, rel, ok := projectroot.SessionAddress(token); ok {
		return PathIdentity{ScopeRel: sessionFileAddress(area, rel)}
	}
	if len(roots.Roots) > 0 {
		if abs, root, err := projectroot.ResolveAbs(roots.Roots, roots.ActiveRootID, token); err == nil && !root.External {
			return PathIdentity{RootID: root.ID, ScopeRel: projectroot.ScopeRel(root, abs)}
		}
	}
	if rel, ok := NormalizeCitationPath(roots.ProjectDir, token); ok {
		return PathIdentity{ScopeRel: rel}
	}
	// Without a project directory, bare relative tokens are still ledger keys.
	if strings.TrimSpace(roots.ProjectDir) == "" {
		if rel := NormalizeLedgerPath(token); rel != "" && !sandbox.HasParentTraversal(rel) {
			return PathIdentity{ScopeRel: rel}
		}
	}
	return PathIdentity{}
}

// CustodyKey maps a path token to the ledger key custody is indexed under:
// the session-folder display key for a path in an attached root, else the
// normalized unrooted token.
func CustodyKey(roots CitationRoots, token string) string {
	id := custodyIdentity(roots, token)
	if id.RootID != "" {
		return NormalizeLedgerPath(projectroot.DisplayPath(roots.Roots, roots.ActiveRootID, id.RootID, id.ScopeRel))
	}
	return id.ScopeRel
}

// custodyIdentity is where the origin of a file is recorded. A path that is in
// no attached root, or that cannot be read now, is recorded as it is spelled.
func custodyIdentity(roots CitationRoots, token string) PathIdentity {
	if id := ResolvePathIdentity(roots, token); id.ScopeRel != "" {
		return id
	}
	return PathIdentity{ScopeRel: NormalizeLedgerPath(token)}
}

// resolveScopeRel maps a token to its durable ledger key: the root-relative
// path when it resolves under an attached root, else the normalized
// token. The second result reports whether the token is a ledger key at all.
func resolveScopeRel(roots CitationRoots, token string) (string, bool) {
	id := ResolvePathIdentity(roots, token)
	if id.ScopeRel == "" {
		return "", false
	}
	return id.ScopeRel, true
}

// pathRootIDs returns every root a stored path key on rec was observed under:
// its own list when present, else the record's primary root.
func (rec Record) pathRootIDs(key string) []string {
	if ids, ok := rec.paths.owners[key]; ok {
		return ids
	}
	return []string{rec.RootID}
}

// StampDisplayKeys computes the session-folder display token for every
// indexed path on rec against the session's current active root, so ledger
// assembly keys rooted records by (root_id, scope_rel) rendered in the
// session folder. Records without rooted identity keep their stored keys.
func StampDisplayKeys(roots CitationRoots, rec *Record) {
	if rec == nil || len(roots.Roots) == 0 {
		return
	}
	for _, key := range IndexedPathsForRecord(*rec) {
		for _, rootID := range rec.pathRootIDs(key) {
			if rootID == "" {
				continue
			}
			// Bare off the active root, @label-qualified off any other.
			display := projectroot.DisplayPath(roots.Roots, roots.ActiveRootID, rootID, key)
			if display == "" || display == key {
				continue
			}
			if rec.paths.display == nil {
				rec.paths.display = make(map[PathIdentity]string)
			}
			rec.paths.display[PathIdentity{RootID: rootID, ScopeRel: key}] = display
		}
	}
}

// DisplayPathsForRecord returns the session-folder display token for every
// indexed path on rec, falling back to the stored key when the record
// carries no display stamp.
func DisplayPathsForRecord(rec Record) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(rec.paths.touched)+1)
	add := func(stored string) {
		stored = NormalizeLedgerPath(stored)
		if stored == "" {
			return
		}
		for _, display := range recordDisplayKeys(rec, stored) {
			if _, ok := seen[display]; ok {
				continue
			}
			seen[display] = struct{}{}
			out = append(out, display)
		}
	}
	add(rec.Path)
	for _, p := range rec.paths.touched {
		add(p)
	}
	for p := range rec.grepLines {
		add(p)
	}
	return out
}

// PrimaryLedgerPath returns the ledger key of the record's primary path: Path as
// the session folder spells it, so it names the right file in another folder.
func (rec Record) PrimaryLedgerPath() string {
	stored := NormalizeLedgerPath(rec.Path)
	if display := rec.paths.display[PathIdentity{RootID: rec.RootID, ScopeRel: stored}]; display != "" {
		return NormalizeLedgerPath(display)
	}
	return stored
}

// storedPath translates a ledger key into the key rec stores the path under. It
// reports false when rec did not observe that file, also when rec holds the same
// relative path of another folder.
func (rec Record) storedPath(ledgerKey string) (string, bool) {
	key := NormalizeLedgerPath(ledgerKey)
	if key == "" {
		return "", false
	}
	if rec.storesPath(key) && slices.Contains(recordDisplayKeys(rec, key), key) {
		return key, true
	}
	for id := range rec.paths.display {
		if rec.storesPath(id.ScopeRel) && slices.Contains(recordDisplayKeys(rec, id.ScopeRel), key) {
			return id.ScopeRel, true
		}
	}
	return "", false
}

func (rec Record) storesPath(stored string) bool {
	if NormalizeLedgerPath(rec.Path) == stored || slices.Contains(rec.paths.touched, stored) {
		return true
	}
	_, ok := rec.grepLines[stored]
	return ok
}

// ObservationPathKey returns the ledger key under which rec holds the cited path,
// or "" when it holds none. It follows LedgerPathKey, so a citation with a handle
// names the same file as one without: a bare path another record observed in the
// session folder never names rec's file in another folder.
func ObservationPathKey(roots CitationRoots, ev Ledger, rec Record, token string) string {
	held := make(map[string][]string)
	for _, key := range DisplayPathsForRecord(rec) {
		held[key] = []string{rec.Handle}
	}
	key := LedgerPathKey(roots, token, held)
	if key == "" || key == NormalizeLedgerPath(token) {
		return key
	}
	if cited := NormalizeResolvePath(roots, token); cited != key && len(ev.ByPath[cited]) > 0 {
		return ""
	}
	return key
}

// PathIdentitiesForRecord returns the (root, scope-relative) pairs opened or
// modified on rec in deterministic order. Grep match results do not open files
// and are excluded.
func PathIdentitiesForRecord(rec Record) []PathIdentity {
	if rec.Kind == "grep" {
		return nil
	}
	seen := map[PathIdentity]struct{}{}
	out := make([]PathIdentity, 0, len(rec.paths.touched)+1)
	add := func(stored string) {
		stored = NormalizeLedgerPath(stored)
		if stored == "" {
			return
		}
		for _, rootID := range rec.pathRootIDs(stored) {
			id := PathIdentity{RootID: rootID, ScopeRel: stored}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	add(rec.Path)
	for _, p := range rec.paths.touched {
		add(p)
	}
	return out
}
