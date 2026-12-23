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
	switch f.Properties.Lycaon.Disposition {
	case api.FindingDispositionFP, api.FindingDispositionAcceptedRisk:
		return false
	default:
		return true
	}
}

// InventoryScope is what one reader may see of the scans of one root.
type InventoryScope struct {
	// RootPath is the root's canonical path; empty means every root.
	RootPath string
	// Readable is the reader's path filter; nil means every path.
	Readable func(rel string) bool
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

// Scan drops the findings the reader may not see and counts the rest again.
// It reports whether anything was dropped.
func (s InventoryScope) Scan(scan api.CodeScan) (api.CodeScan, bool) {
	kept := s.Findings(scan.Findings)
	if len(kept) == len(scan.Findings) {
		return scan, false
	}
	scan.Findings = kept
	scan.FindingsCount = len(kept)
	scan.FindingsByLevel = CountFindingsByLevel(kept)
	return scan, true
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
