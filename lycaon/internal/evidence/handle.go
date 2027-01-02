package evidence

import (
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
)

// ResolveHandle returns the ledger record for handle.
func ResolveHandle(ev Ledger, handle string) (Record, bool) {
	handle = strings.TrimSpace(handle)
	if handle == "" || ev.Handles == nil {
		return Record{}, false
	}
	rec, ok := ev.Handles[handle]
	return rec, ok
}

// ResolveHandleToken replaces a leading handle while preserving its suffix.
func ResolveHandleToken(ev Ledger, token string) string {
	m := handleTokenPrefixRE.FindStringSubmatch(token)
	if m == nil {
		return token
	}
	rec, ok := ResolveHandle(ev, m[1])
	if !ok || strings.TrimSpace(rec.Path) == "" {
		return token
	}
	return rec.Path + m[2]
}

// ResolveHandleTokens maps ResolveHandleToken across display tokens.
func ResolveHandleTokens(ev Ledger, tokens []string) []string {
	if len(tokens) == 0 {
		return tokens
	}
	out := make([]string, len(tokens))
	for i, token := range tokens {
		out[i] = ResolveHandleToken(ev, token)
	}
	return out
}

// HandlesForPath lists the records of a path in the order in which a citation rests on
// them: this session's own before a worker's, and among each the last before an
// earlier one. Every choice between records of one path starts from this order and
// adds only what makes a record fit the citation.
func HandlesForPath(ev Ledger, path string) []string {
	indexed := ev.byPathOrder[path]
	if len(indexed) == 0 {
		indexed = ev.ByPath[path]
	}
	own, workers := make([]string, 0, len(indexed)), []string(nil)
	for _, handle := range slices.Backward(indexed) {
		if _, known := ev.Handles[handle]; !known {
			continue
		}
		if IsLegNamespacedHandle(handle) {
			workers = append(workers, handle)
		} else {
			own = append(own, handle)
		}
	}
	return append(own, workers...)
}

// HandleForPath returns the first of HandlesForPath limited to the given kinds.
// When kinds is empty, any kind matches.
func HandleForPath(ev Ledger, path string, kinds ...string) (string, bool) {
	path = NormalizeLedgerPath(path)
	if path == "" {
		return "", false
	}
	kindSet := kindFilterSet(kinds)
	for _, handle := range HandlesForPath(ev, path) {
		if len(kindSet) > 0 {
			if _, ok := kindSet[ev.Handles[handle].Kind]; !ok {
				continue
			}
		}
		return handle, true
	}
	return "", false
}

func kindFilterSet(kinds []string) map[string]struct{} {
	if len(kinds) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(kinds))
	for _, k := range kinds {
		k = strings.TrimSpace(strings.ToLower(k))
		if k != "" {
			out[k] = struct{}{}
		}
	}
	return out
}

// LineInRanges reports whether line falls in any inclusive ReadRange for the path.
func LineInRanges(line int, ranges []LineRange) bool {
	if line <= 0 {
		return false
	}
	for _, r := range ranges {
		if line >= r.Start && line <= r.End {
			return true
		}
	}
	return false
}

// ExcerptMatchesHandle reports whether excerpt is a verbatim substring of the handle body
// and line falls within recorded ranges when any are set.
func ExcerptMatchesHandle(ev Ledger, handle, path string, line int, excerpt string) bool {
	ok, _ := VerifyHandle(ev, handle, Claim{
		Handle:  handle,
		Path:    path,
		Line:    line,
		Excerpt: excerpt,
	})
	return ok
}

// IsLegNamespacedHandle reports whether handle carries a worker-leg prefix
// applied by NamespaceLedger.
func IsLegNamespacedHandle(handle string) bool {
	return strings.Contains(strings.TrimSpace(handle), ":")
}

// NamespaceLedger prefixes every handle with legID for synthesis union merges. The
// leg's own writes stay behind: they are not the writes of the session that reads it.
// Files in the leg's own folders get keys that name no file of that session.
func NamespaceLedger(ev Ledger, legID string) Ledger {
	legID = strings.TrimSpace(legID)
	if legID == "" {
		return ev
	}
	out := InitLedger()
	out.handleOrder = append([]string(nil), ev.handleOrder...)
	handleMap := make(map[string]string, len(ev.Handles))
	for handle, rec := range ev.Handles {
		prefixed := legID + ":" + handle
		cloned := cloneRecord(rec)
		cloned.Handle = prefixed
		for _, p := range IndexedPathsForRecord(rec) {
			if key := legFileKey(rec, legID, p); key != p && slices.Contains(rec.pathRootIDs(p), "") {
				if cloned.paths.display == nil {
					cloned.paths.display = map[PathIdentity]string{}
				}
				cloned.paths.display[PathIdentity{ScopeRel: p}] = key
			}
		}
		if cloned.SupersededBy != "" {
			cloned.SupersededBy = legID + ":" + cloned.SupersededBy
		}
		out.Handles[prefixed] = cloned
		handleMap[handle] = prefixed
	}
	out.handleOrder = make([]string, 0, len(ev.handleOrder))
	for _, handle := range ev.handleOrder {
		if prefixed, ok := handleMap[handle]; ok {
			out.handleOrder = append(out.handleOrder, prefixed)
		}
	}
	out.observationOrder = make([]string, 0, len(ev.observationOrder))
	for _, handle := range ev.observationOrder {
		if prefixed, ok := handleMap[handle]; ok {
			out.observationOrder = append(out.observationOrder, prefixed)
		}
	}
	for path, handles := range ev.ByPath {
		for _, handle := range handles {
			if prefixed, ok := handleMap[handle]; ok {
				key := legFileKey(ev.Handles[handle], legID, path)
				out.ByPath[key] = append(out.ByPath[key], prefixed)
				if tier, ok := ev.PathFidelity[path]; ok && key != path {
					out.PathFidelity[key] = mergePathFidelity(out.PathFidelity[key], tier)
				}
			}
		}
	}
	for path, handles := range ev.byPathOrder {
		for _, handle := range handles {
			if prefixed, ok := handleMap[handle]; ok {
				key := legFileKey(ev.Handles[handle], legID, path)
				out.byPathOrder[key] = append(out.byPathOrder[key], prefixed)
			}
		}
	}
	for path, tier := range ev.PathFidelity {
		if _, _, own := projectroot.SessionAddress(path); !own {
			out.PathFidelity[path] = mergePathFidelity(out.PathFidelity[path], tier)
		}
	}
	if len(ev.unavailableBodies) > 0 {
		out.unavailableBodies = make(map[string]struct{}, len(ev.unavailableBodies))
		for handle := range ev.unavailableBodies {
			if prefixed, ok := handleMap[handle]; ok {
				out.unavailableBodies[prefixed] = struct{}{}
			} else if trimmed := strings.TrimSpace(handle); trimmed != "" {
				out.unavailableBodies[legID+":"+trimmed] = struct{}{}
			}
		}
	}
	return out
}

// legFileKey is the key under which another session holds the file that rec, a
// record of the leg, holds under key.
func legFileKey(rec Record, legID, key string) string {
	if _, _, own := projectroot.SessionAddress(key); !own {
		return key
	}
	var abs string
	if rec.SourceDelivery != nil && NormalizeLedgerPath(rec.Path) == key {
		if path, outside := strings.CutPrefix(rec.SourceDelivery.Source.SourceID, "disk:/"); outside {
			abs = path
		}
	}
	return FileInSession(legID, key, abs).identityFor("").ScopeRel
}

func cloneRecord(rec Record) Record {
	out := rec
	if rec.SourceDelivery != nil {
		value := *rec.SourceDelivery
		out.SourceDelivery = &value
	}
	if len(rec.paths.touched) > 0 {
		out.paths.touched = append([]string(nil), rec.paths.touched...)
	}
	if len(rec.urls.touched) > 0 {
		out.urls.touched = append([]string(nil), rec.urls.touched...)
	}
	if len(rec.urls.shown) > 0 {
		out.urls.shown = append([]string(nil), rec.urls.shown...)
	}
	if rec.urls.titles != nil {
		out.urls.titles = make(map[string]string, len(rec.urls.titles))
		for u, t := range rec.urls.titles {
			out.urls.titles[u] = t
		}
	}
	if len(rec.LineRanges) > 0 {
		out.LineRanges = append([]LineRange(nil), rec.LineRanges...)
	}
	if len(rec.Body) > 0 {
		out.Body = append([]string(nil), rec.Body...)
	}
	if rec.grepLines != nil {
		out.grepLines = make(map[string]map[int]string, len(rec.grepLines))
		for path, byLine := range rec.grepLines {
			cloned := make(map[int]string, len(byLine))
			for line, content := range byLine {
				cloned[line] = content
			}
			out.grepLines[path] = cloned
		}
	}
	if rec.paths.tiers != nil {
		out.paths.tiers = make(map[string]string, len(rec.paths.tiers))
		for path, tier := range rec.paths.tiers {
			out.paths.tiers[path] = tier
		}
	}
	if rec.paths.owners != nil {
		out.paths.owners = make(map[string][]string, len(rec.paths.owners))
		for path, rootIDs := range rec.paths.owners {
			out.paths.owners[path] = slices.Clone(rootIDs)
		}
	}
	out.paths.display = maps.Clone(rec.paths.display)
	return out
}
