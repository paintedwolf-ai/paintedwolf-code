package scan

import (
	"fmt"
	"slices"
	"strings"
	"time"

	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
)

// PassRootAnswer is what one pass established about one of its roots.
type PassRootAnswer struct {
	// Running reports that a scan bound to the pass has not finished.
	Running bool
	// Complete means every wanted scanner completed with complete coverage.
	Complete bool
	// ResultsAvailable means every wanted scanner completed with usable coverage.
	ResultsAvailable  bool
	ResultDigest      string
	InventoryRevision string
}

// CoverageUsable reports whether a completed scan's coverage produced usable
// results.
func CoverageUsable(status api.ScanCoverageStatus) bool {
	switch status {
	case api.ScanCoverageComplete, api.ScanCoverageBounded, api.ScanCoveragePartial:
		return true
	case api.ScanCoverageUnavailable:
		return false
	default:
		return false
	}
}

// AnswerPassRoot is the only place that decides whether a pass covered a root.
// wanted is the pass's scanners for the root; scans are the pass's scans of it,
// newest first, and the newest scan of each scanner decides.
func AnswerPassRoot(passID string, wanted []string, scans []api.CodeScan) (PassRootAnswer, error) {
	revision, err := scanfindings.InventoryRevision(scans)
	if err != nil {
		return PassRootAnswer{}, err
	}
	out := PassRootAnswer{
		ResultDigest:      ComputePassRootResultDigest(passID, scans),
		InventoryRevision: revision,
	}
	out.Running = slices.ContainsFunc(scans, func(s api.CodeScan) bool { return s.Status.IsActive() })
	results, missing := passRootResults(wanted, scans)
	out.ResultsAvailable = len(wanted) > 0 && len(missing) == 0 && !out.Running &&
		!slices.ContainsFunc(results, func(s api.CodeScan) bool { return !CoverageUsable(s.CoverageStatus) })
	out.Complete = out.ResultsAvailable &&
		!slices.ContainsFunc(results, func(s api.CodeScan) bool { return s.CoverageStatus != api.ScanCoverageComplete })
	return out, nil
}

// AnswerRequiredRoot evaluates one frozen root of a pass. A root missing a
// category that another folder covered is never complete.
func AnswerRequiredRoot(passID string, root RequiredRoot, passScanners []string, scans []api.CodeScan) (PassRootAnswer, error) {
	answer, err := AnswerPassRoot(passID, root.WantedScanners(passScanners), scans)
	if err != nil {
		return PassRootAnswer{}, err
	}
	if len(root.MissingCategories) > 0 {
		answer.Complete = false
	}
	return answer, nil
}

// MissingPassResults lists the wanted scanners that owe the pass a result for a
// root, given the pass's scans of it, newest first.
func MissingPassResults(wanted []string, scans []api.CodeScan) []string {
	_, missing := passRootResults(wanted, scans)
	return missing
}

// OwedScans stands in for the scans the pass owes rootID and never began, given
// its scans of that root: each covers the whole root since the pass started, is
// pending while the pass runs, and was canceled once it settled.
func (p PassRecord) OwedScans(rootID string, scans []api.CodeScan) ([]api.CodeScan, error) {
	canonicalPath := ""
	if i := slices.IndexFunc(p.RequiredRoots, func(r RequiredRoot) bool { return r.RootID == rootID }); i >= 0 {
		canonicalPath = p.RequiredRoots[i].CanonicalPath
	}
	var out []api.CodeScan
	for _, scannerID := range MissingPassResults(p.WantedScanners(rootID), scans) {
		if slices.ContainsFunc(scans, func(s api.CodeScan) bool { return s.ScannerID == scannerID }) {
			continue
		}
		since, err := p.start()
		if err != nil {
			return nil, err
		}
		status := api.CodeScanStatusCanceled
		if p.State == PassStateRunning {
			status = api.CodeScanStatusPending
		}
		out = append(out, api.CodeScan{CanonicalPath: canonicalPath, ScannerID: scannerID, AssessmentID: p.PassID, Status: status, TargetKind: api.ScanTargetFull, CreatedAt: since})
	}
	return out, nil
}

// Confirm dates a scan by when the pass that lists it took it for the present
// tree, which is later than the scan itself when the pass reused it.
func (p PassRecord) Confirm(s api.CodeScan) (api.CodeScan, error) {
	since, err := p.start()
	if err != nil {
		return s, err
	}
	if s.CreatedAt.Before(since) {
		s.CreatedAt = since
	}
	return s, nil
}

func (p PassRecord) start() (time.Time, error) {
	since, err := time.Parse(time.RFC3339, p.StartedAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("start of pass %s: %w", p.PassID, err)
	}
	return since, nil
}

func passRootResults(wanted []string, scans []api.CodeScan) (results []api.CodeScan, missing []string) {
	for _, scannerID := range wanted {
		i := slices.IndexFunc(scans, func(s api.CodeScan) bool { return s.ScannerID == scannerID })
		if i < 0 || scans[i].Status != api.CodeScanStatusComplete {
			missing = append(missing, scannerID)
			continue
		}
		results = append(results, scans[i])
	}
	return results, missing
}

// FullPassTarget names one folder and scanner a pass owes.
type FullPassTarget struct {
	CanonicalPath string
	ScannerID     string
}

// PassTargets returns the (folder, scanner) pairs a pass owes, asking
// WantedScanners for each frozen root, or primaryPath and passScanners when no
// roots were frozen.
func PassTargets(primaryPath string, passScanners []string, requiredRoots []RequiredRoot) []FullPassTarget {
	if len(requiredRoots) == 0 {
		out := make([]FullPassTarget, 0, len(passScanners))
		for _, scannerID := range passScanners {
			out = append(out, FullPassTarget{CanonicalPath: primaryPath, ScannerID: scannerID})
		}
		return out
	}
	ordered := make([]RequiredRoot, 0, len(requiredRoots))
	for _, r := range requiredRoots {
		if primaryPath != "" && r.CanonicalPath == primaryPath {
			ordered = append(ordered, r)
		}
	}
	for _, r := range requiredRoots {
		if primaryPath == "" || r.CanonicalPath != primaryPath {
			ordered = append(ordered, r)
		}
	}
	var out []FullPassTarget
	for _, r := range ordered {
		path := r.CanonicalPath
		if path == "" && len(requiredRoots) == 1 {
			path = primaryPath
		}
		for _, scannerID := range r.WantedScanners(passScanners) {
			out = append(out, FullPassTarget{CanonicalPath: path, ScannerID: scannerID})
		}
	}
	return out
}

// WantedScanners are the scanners a pass owes this root.
func (r RequiredRoot) WantedScanners(passScanners []string) []string {
	if len(r.Scanners) > 0 {
		return r.Scanners
	}
	if len(r.MissingCategories) > 0 {
		return nil
	}
	return passScanners
}

func normalizeScanCategories(in []api.ScanCategory) []api.ScanCategory {
	if len(in) == 0 {
		return nil
	}
	out := make([]api.ScanCategory, 0, len(in))
	seen := make(map[api.ScanCategory]bool, len(in))
	for _, c := range in {
		c = api.ScanCategory(strings.TrimSpace(string(c)))
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	slices.Sort(out)
	return out
}

// WantedScanners are the scanners the pass owes rootID.
func (p PassRecord) WantedScanners(rootID string) []string {
	i := slices.IndexFunc(p.RequiredRoots, func(r RequiredRoot) bool { return r.RootID == rootID })
	if i < 0 {
		return nil
	}
	return p.RequiredRoots[i].WantedScanners(p.Scanners)
}

const sessionProofAudienceSuffix = ":workflow"

// SessionProofAudience is the recipient a session's pass proofs are bound to.
// Durable proofs, SQL answers and the workflow gate all name it.
func SessionProofAudience(sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	return sessionID + sessionProofAudienceSuffix
}
