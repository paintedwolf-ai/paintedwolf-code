package evidence

import "slices"

// RecordAux carries unexported index fields for durable store round-trip.
type RecordAux struct {
	PathsTouched      []string
	URLsTouched       []string
	URLTitles         map[string]string
	URLsShown         []string
	GrepLines         map[string]map[int]string
	PathTiers         map[string]string
	UntrustedContent  bool
	ExternalCustody   bool
	CustodyTree       bool
	CustodySeq        int
	CustodyCoversUpTo *int
	// PathRoots maps a stored path key to every root ID it was observed under,
	// unless that is the record's primary RootID alone; an empty ID marks an
	// unrooted token.
	PathRoots map[string][]string
}

// CloneRecordForStore copies auxiliary index fields for persistence.
func CloneRecordForStore(rec Record) RecordAux {
	cloned := cloneRecord(rec)
	out := RecordAux{
		PathsTouched:     append([]string(nil), cloned.paths.touched...),
		URLsTouched:      append([]string(nil), cloned.urls.touched...),
		URLTitles:        cloned.urls.titles,
		URLsShown:        append([]string(nil), cloned.urls.shown...),
		UntrustedContent: cloned.UntrustedContent,
		ExternalCustody:  cloned.Custody.External,
		CustodyTree:      cloned.Custody.Tree,
		CustodySeq:       cloned.Custody.Seq,
		PathRoots:        cloned.paths.owners,
	}
	if cloned.Custody.CoversUpTo != nil {
		v := *cloned.Custody.CoversUpTo
		out.CustodyCoversUpTo = &v
	}
	if cloned.grepLines != nil {
		out.GrepLines = make(map[string]map[int]string, len(cloned.grepLines))
		for path, byLine := range cloned.grepLines {
			lineCopy := make(map[int]string, len(byLine))
			for line, content := range byLine {
				lineCopy[line] = content
			}
			out.GrepLines[path] = lineCopy
		}
	}
	if cloned.paths.tiers != nil {
		out.PathTiers = make(map[string]string, len(cloned.paths.tiers))
		for path, tier := range cloned.paths.tiers {
			out.PathTiers[path] = tier
		}
	}
	return out
}

// ApplyRecordAux restores auxiliary index fields after loading from the store.
func ApplyRecordAux(rec *Record, aux RecordAux) {
	if rec == nil {
		return
	}
	rec.paths.touched = append([]string(nil), aux.PathsTouched...)
	rec.urls.touched = append([]string(nil), aux.URLsTouched...)
	rec.urls.shown = append([]string(nil), aux.URLsShown...)
	rec.urls.titles = nil
	for u, t := range aux.URLTitles {
		rec.touchURLTitle(u, t)
	}
	if aux.GrepLines != nil {
		rec.grepLines = make(map[string]map[int]string, len(aux.GrepLines))
		for path, byLine := range aux.GrepLines {
			path = NormalizeLedgerPath(path)
			rec.grepLines[path] = make(map[int]string, len(byLine))
			for line, content := range byLine {
				rec.grepLines[path][line] = content
			}
		}
	}
	if aux.PathTiers != nil {
		rec.paths.tiers = make(map[string]string, len(aux.PathTiers))
		for path, tier := range aux.PathTiers {
			rec.paths.tiers[NormalizeLedgerPath(path)] = tier
		}
	}
	if aux.PathRoots != nil {
		rec.paths.owners = make(map[string][]string, len(aux.PathRoots))
		for path, rootIDs := range aux.PathRoots {
			rec.paths.owners[NormalizeLedgerPath(path)] = slices.Clone(rootIDs)
		}
	}
	if aux.UntrustedContent {
		rec.UntrustedContent = true
	}
	if aux.ExternalCustody {
		rec.Custody.External = true
	}
	if aux.CustodyTree {
		rec.Custody.Tree = true
	}
	if aux.CustodySeq > 0 {
		rec.Custody.Seq = aux.CustodySeq
	}
	if aux.CustodyCoversUpTo != nil {
		v := *aux.CustodyCoversUpTo
		rec.Custody.CoversUpTo = &v
	}
}
