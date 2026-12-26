package evidence

import (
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
// the session's active root. Tokens that resolve under no attached root —
// including approved external roots — retain a normalized token and empty RootID.
func ResolvePathIdentity(roots CitationRoots, token string) PathIdentity {
	token = NormalizeLedgerPath(token)
	if token == "" || sandbox.HasParentTraversal(token) {
		return PathIdentity{}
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

// pathRootID returns the root ID for a stored path key on rec: the
// per-path override when present, else the record's primary root.
func (rec Record) pathRootID(key string) string {
	if id, ok := rec.rooted.owners[key]; ok {
		return id
	}
	return rec.RootID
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
		display := displayKeyForStoredPath(roots, *rec, key)
		if display == "" || display == key {
			continue
		}
		if rec.rooted.display == nil {
			rec.rooted.display = make(map[string]string)
		}
		rec.rooted.display[key] = display
	}
}

// displayKeyForStoredPath renders a stored path key in the session folder.
// Unrooted keys display as stored; rooted keys render bare off
// the active root and @label-qualified off any other attached root.
func displayKeyForStoredPath(roots CitationRoots, rec Record, key string) string {
	rootID := rec.pathRootID(key)
	if rootID == "" {
		return key
	}
	return projectroot.DisplayPath(roots.Roots, roots.ActiveRootID, rootID, key)
}

// DisplayPathsForRecord returns the session-folder display token for every
// indexed path on rec, falling back to the stored key when the record
// carries no display stamp.
func DisplayPathsForRecord(rec Record) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(rec.pathsTouched)+1)
	add := func(stored string) {
		stored = NormalizeLedgerPath(stored)
		if stored == "" {
			return
		}
		display := stored
		if keyed, ok := rec.rooted.display[stored]; ok && keyed != "" {
			display = keyed
		}
		display = NormalizeLedgerPath(display)
		if display == "" {
			return
		}
		if _, ok := seen[display]; ok {
			return
		}
		seen[display] = struct{}{}
		out = append(out, display)
	}
	add(rec.Path)
	for _, p := range rec.pathsTouched {
		add(p)
	}
	for p := range rec.grepLines {
		add(p)
	}
	return out
}

// PathIdentitiesForRecord returns the (root, scope-relative) pairs opened or
// modified on rec in deterministic order. Grep match results do not open files
// and are excluded.
func PathIdentitiesForRecord(rec Record) []PathIdentity {
	if rec.Kind == "grep" {
		return nil
	}
	seen := map[PathIdentity]struct{}{}
	out := make([]PathIdentity, 0, len(rec.pathsTouched)+1)
	add := func(stored string) {
		stored = NormalizeLedgerPath(stored)
		if stored == "" {
			return
		}
		id := PathIdentity{RootID: rec.pathRootID(stored), ScopeRel: stored}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	add(rec.Path)
	for _, p := range rec.pathsTouched {
		add(p)
	}
	return out
}
