package findings

import (
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

var groupIDPattern = regexp.MustCompile(`^group:[0-9a-f]{32}$`)

// IsGroupID reports whether id has the form FindingGroupID mints.
func IsGroupID(id string) bool { return groupIDPattern.MatchString(id) }

// Covers reports whether the set-aside accounts for a group, by id or selector.
func (s SetAside) Covers(g InventoryGroup) bool {
	for _, id := range s.GroupIDs {
		if strings.TrimSpace(id) == g.ID {
			return true
		}
	}
	return s.Selects(g)
}

// Open reports whether a finding still needs attention: nobody marked it a
// false positive or accepted its risk.
func Open(f api.SecurityFinding) bool {
	if f.Properties == nil || f.Properties.Lycaon == nil {
		return true
	}
	disposition := f.Properties.Lycaon.Disposition
	return disposition != api.FindingDispositionFP && disposition != api.FindingDispositionAcceptedRisk
}

// PathScope is the compiled path visibility of one reader in one root.
// Readable enforces path visibility (including unconditional checks such as
// recovery folders and root bounds); Restricted reports whether the reader's
// profile restricts readable paths, so stored counts must be narrowed from
// retained findings rather than read from whole-scan summaries.
type PathScope struct {
	Readable   func(rel string) bool
	Restricted bool
}

// InventoryScope is what one reader may see of the scans of one root.
type InventoryScope struct {
	// RootPath is the root's canonical path; empty means every root.
	RootPath string
	// Readable is the reader's path filter; nil means every path.
	Readable func(rel string) bool
	// Restricted reports whether the reader's profile restricts readable paths.
	Restricted bool
}

func (s InventoryScope) PathReadable(rel string) bool {
	rel = strings.TrimSpace(rel)
	return rel == "" || s.Readable == nil || s.Readable(rel)
}

func (s InventoryScope) PathsReadable(paths []string) []string {
	var out []string
	for _, p := range paths {
		if s.PathReadable(p) {
			out = append(out, p)
		}
	}
	return out
}

// Findings keeps the findings whose every named place is readable.
func (s InventoryScope) Findings(findings []api.SecurityFinding) []api.SecurityFinding {
	out := make([]api.SecurityFinding, 0, len(findings))
	for _, f := range findings {
		if s.findingReadable(f) {
			out = append(out, f)
		}
	}
	return out
}

func (s InventoryScope) findingReadable(f api.SecurityFinding) bool {
	if !s.locationsReadable(f.Locations) {
		return false
	}
	flow := f.Dataflow
	return flow == nil ||
		s.traceReadable(flow.Source) && s.locationsReadable(flow.Intermediates) && s.traceReadable(flow.Sink)
}

func (s InventoryScope) traceReadable(trace *api.SecurityFindingCallTrace) bool {
	for ; trace != nil; trace = trace.Callee {
		if !s.PathReadable(trace.Location.URI) || !s.locationsReadable(trace.Intermediates) {
			return false
		}
	}
	return true
}

func (s InventoryScope) locationsReadable(locations []api.SecurityFindingLocation) bool {
	for _, loc := range locations {
		if !s.PathReadable(loc.URI) {
			return false
		}
	}
	return true
}

// Limited reports whether the reader's profile restricts which paths it may see.
func (s InventoryScope) Limited() bool { return s.Restricted }

// ScanCounts is what one reader may know about a scan's finding counts.
type ScanCounts struct {
	// Stored is the visible stored finding count, or nil when unknown.
	Stored *int64
	// Merged is the visible merged finding count, or nil when unknown.
	Merged *int64
	// ByLevel holds visible finding counts by severity level when known.
	ByLevel map[string]int
	// Known reports whether Stored and ByLevel are known for this reader.
	Known bool
	// Withheld reports whether findings or stored counts were hidden from this reader.
	Withheld bool
	// MergedWithheld reports whether the merged count is withheld from this reader.
	MergedWithheld bool
	// Unchecked reports that retained findings are missing for a scan that had
	// findings, so open-finding or reader-scoped checks cannot be verified.
	Unchecked bool
}

func storedFindingTotal(scan api.CodeScan) (total int, hasSet bool) {
	if scan.FindingSetID != "" {
		if len(scan.Findings) > 0 {
			return len(scan.Findings), true
		}
		if scan.FindingsStored == nil {
			return 0, false
		}
		return *scan.FindingsStored, true
	}
	if scan.Status != api.CodeScanStatusComplete {
		return 0, false
	}
	if len(scan.Findings) > 0 {
		return len(scan.Findings), true
	}
	if scan.FindingsStored != nil {
		return *scan.FindingsStored, true
	}
	if scan.FindingsCount > 0 {
		return scan.FindingsCount, true
	}
	return 0, false
}

// ViewScan is the single scope answer for one scan: it returns the scan
// narrowed to readable findings alongside the counts and withheld flags the
// reader may see. Unrestricted profiles keep stored totals when details are
// pruned, while retained findings in unconditionally excluded paths are
// dropped and reported as withheld consistently across every surface.
func (s InventoryScope) ViewScan(scan api.CodeScan) (api.CodeScan, ScanCounts) {
	total, hasSet := storedFindingTotal(scan)
	if !hasSet {
		if scan.Status == api.CodeScanStatusComplete || scan.FindingSetID != "" {
			return scan, ScanCounts{Unchecked: true, MergedWithheld: s.Limited()}
		}
		return scan, ScanCounts{}
	}
	pruned := scan.DetailPrunedAt != ""
	if pruned {
		if !s.Limited() {
			stored := int64(total)
			merged := int64(scan.FindingsMerged)
			byLevel := scan.FindingsByLevel
			if len(byLevel) == 0 && len(scan.Findings) > 0 {
				byLevel = CountFindingsByLevel(scan.Findings)
			}
			return scan, ScanCounts{
				Stored:    &stored,
				Merged:    &merged,
				ByLevel:   byLevel,
				Known:     true,
				Unchecked: total > 0,
			}
		}
		if total == 0 {
			zero := int64(0)
			return scan, ScanCounts{Stored: &zero, Known: true, MergedWithheld: true}
		}
		return scan, ScanCounts{Unchecked: true, MergedWithheld: true}
	}
	if total == 0 {
		zero := int64(0)
		if !s.Limited() {
			merged := int64(scan.FindingsMerged)
			return scan, ScanCounts{Stored: &zero, Merged: &merged, Known: true}
		}
		return scan, ScanCounts{Stored: &zero, Known: true, MergedWithheld: true}
	}
	if s.Readable != nil {
		if len(scan.Findings) == 0 {
			return scan, ScanCounts{Withheld: true, MergedWithheld: true}
		}
		kept := s.Findings(scan.Findings)
		dropped := len(kept) < len(scan.Findings)
		stored := int64(len(kept))
		byLevel := CountFindingsByLevel(kept)
		scoped := scan
		if dropped {
			scoped.Findings = kept
			scoped.FindingsCount = len(kept)
			scoped.FindingsStored = new(len(kept))
			scoped.FindingsByLevel = byLevel
		}
		if !s.Limited() && !dropped {
			merged := int64(scan.FindingsMerged)
			return scoped, ScanCounts{
				Stored:  &stored,
				Merged:  &merged,
				ByLevel: byLevel,
				Known:   true,
			}
		}
		return scoped, ScanCounts{
			Stored:         &stored,
			ByLevel:        byLevel,
			Known:          true,
			Withheld:       dropped,
			MergedWithheld: true,
		}
	}
	if !s.Limited() {
		stored := int64(total)
		merged := int64(scan.FindingsMerged)
		byLevel := scan.FindingsByLevel
		if len(byLevel) == 0 && len(scan.Findings) > 0 {
			byLevel = CountFindingsByLevel(scan.Findings)
		}
		return scan, ScanCounts{
			Stored:  &stored,
			Merged:  &merged,
			ByLevel: byLevel,
			Known:   true,
		}
	}
	return scan, ScanCounts{Withheld: true, MergedWithheld: true}
}

// Counts returns the finding counts of scan as this reader may see them.
func (s InventoryScope) Counts(scan api.CodeScan) ScanCounts {
	_, counts := s.ViewScan(scan)
	return counts
}

// Scan drops the findings the reader may not see and counts the rest again.
// It reports whether anything was dropped or withheld.
func (s InventoryScope) Scan(scan api.CodeScan) (api.CodeScan, bool) {
	scoped, counts := s.ViewScan(scan)
	return scoped, counts.Withheld
}

// Scans keeps the root's scans, each narrowed to what the reader may see. It
// reports whether any finding of the root was dropped.
func (s InventoryScope) Scans(scans []api.CodeScan) (kept []api.CodeScan, withheld bool) {
	for _, sc := range scans {
		if s.RootPath != "" && sc.CanonicalPath != s.RootPath {
			continue
		}
		visible, dropped := s.Scan(sc)
		kept = append(kept, visible)
		withheld = withheld || dropped
	}
	return kept, withheld
}
