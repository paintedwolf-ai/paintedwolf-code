package evidence

import (
	"fmt"
	"sort"
	"strings"
)

const (
	ObservedCitationKindPathLine     = "path_line"
	ObservedCitationKindBacktickPath = "backtick_path"
	ObservedCitationKindURL          = "url"
)

// ObservedCitations enumerates normalized ledger tokens eligible for prose membership tests.
func ObservedCitations(ev Ledger) []ObservedCitation {
	if len(ev.Handles) == 0 {
		return nil
	}
	fileNorm := FileRegionNormalizer{}
	var out []ObservedCitation
	seen := map[string]struct{}{}
	add := func(c ObservedCitation) {
		c.Token = strings.TrimSpace(c.Token)
		if c.Token == "" {
			return
		}
		key := c.Kind + "|" + c.Token
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, c)
	}
	for _, handle := range HandlesSorted(ev) {
		if ev.BodyUnavailable(handle) {
			continue
		}
		rec, ok := ev.Handles[handle]
		if !ok {
			continue
		}
		tier := RecordFidelity(rec, ev)
		for _, u := range ObservedURLsForRecord(rec) {
			add(ObservedCitation{Token: u, URL: u, Kind: ObservedCitationKindURL, Fidelity: tier})
		}
		pathLineSeen := map[string]struct{}{}
		pathsWithGrepLines := map[string]struct{}{}
		for stored, lines := range rec.grepLines {
			ptier := pathTrustOnRecord(rec, stored)
			if ptier == FidelityStructured || ptier == "" {
				ptier = tier
			}
			for _, path := range recordDisplayKeys(rec, stored) {
				path = fileNorm.Normalize(path)
				for line := range lines {
					if line <= 0 {
						continue
					}
					token := pathLineCitationKey(path, line)
					pathLineSeen[path+"|"+token] = struct{}{}
					pathsWithGrepLines[path] = struct{}{}
					add(ObservedCitation{
						Token:    token,
						Path:     path,
						Line:     line,
						Kind:     ObservedCitationKindPathLine,
						Fidelity: ptier,
					})
				}
			}
		}
		primaryPath := fileNorm.Normalize(rec.PrimaryLedgerPath())
		indexedPaths := DisplayPathsForRecord(rec)
		for _, path := range indexedPaths {
			stored, _ := rec.storedPath(path)
			ptier := pathTrustOnRecord(rec, stored)
			path = fileNorm.Normalize(path)
			if ptier == "" {
				ptier = tier
			}
			if ev.PathFidelity != nil {
				if t, ok := ev.PathFidelity[path]; ok && t != "" {
					ptier = t
				}
			}
			_, hasLines := pathsWithGrepLines[path]
			if len(rec.grepLines) == 0 && len(rec.LineRanges) > 0 && (primaryPath == "" && len(indexedPaths) == 1 || path == primaryPath) {
				for _, rng := range rec.LineRanges {
					for line := rng.Start; line <= rng.End; line++ {
						if line <= 0 {
							continue
						}
						token := pathLineCitationKey(path, line)
						if _, ok := pathLineSeen[path+"|"+token]; ok {
							continue
						}
						pathLineSeen[path+"|"+token] = struct{}{}
						hasLines = true
						add(ObservedCitation{
							Token:    token,
							Path:     path,
							Line:     line,
							Kind:     ObservedCitationKindPathLine,
							Fidelity: ptier,
						})
					}
				}
			}
			if hasLines || !observedPathEligibleForProse(path) {
				continue
			}
			add(ObservedCitation{
				Token:    path,
				Path:     path,
				Kind:     ObservedCitationKindBacktickPath,
				Fidelity: ptier,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Token < out[j].Token
	})
	return out
}

func observedPathEligibleForProse(path string) bool {
	path = strings.TrimSpace(path)
	if path == "" || path == "." {
		return false
	}
	if len(path) < 3 {
		return false
	}
	return true
}

func pathLineCitationKey(path string, line int) string {
	return fmt.Sprintf("%s:%d", NormalizeLedgerPath(path), line)
}
