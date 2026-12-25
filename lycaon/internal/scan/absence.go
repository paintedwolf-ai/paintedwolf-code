package scan

import (
	"strings"

	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
)

// Absence answers what one scan proves about the findings it did not report.
// Whatever treats a missing finding as gone asks it.
type Absence struct {
	whole bool
	files map[string]bool
}

// AbsenceOf forms the answer from a scan's coverage. Files names what an
// incomplete scan still read in full; nil proves nothing beyond the coverage.
func AbsenceOf(scan *api.CodeScan, files map[string]bool) Absence {
	if scan == nil || scan.Status != api.CodeScanStatusComplete {
		return Absence{}
	}
	return Absence{whole: coverageProvesAbsence(scan.TargetKind, scan.CoverageStatus), files: files}
}

// Proves reports whether the finding would have been reported if it were
// still there.
func (a Absence) Proves(finding api.SecurityFinding) bool {
	if a.whole {
		return true
	}
	read, named := true, false
	scanfindings.VisitFindingLocations(&finding, func(location *api.SecurityFindingLocation) {
		named = true
		read = read && a.files[strings.Trim(location.URI, "/")]
	})
	return named && read
}

// coverageProvesAbsence matches the ledger view: a bounded full pass left out
// files nobody named, while a scan of named files read them.
func coverageProvesAbsence(target api.ScanTargetKind, coverage api.ScanCoverageStatus) bool {
	return coverage == api.ScanCoverageComplete ||
		(target == api.ScanTargetPaths && coverage.IsEstablishesAbsence())
}

// AnswersRequest reports whether a scan can stand for a new request of the
// same work. One that scanning again would complete cannot.
func AnswersRequest(scan *api.CodeScan) bool {
	if scan == nil {
		return false
	}
	return scan.Status != api.CodeScanStatusComplete || !hasRetryableGap(*scan)
}

func hasRetryableGap(scan api.CodeScan) bool {
	for _, warning := range scan.Warnings {
		if WarningRetryable(warning.Kind) {
			return true
		}
	}
	return false
}

// endedEarly reports whether a scan has no complete run behind it, with or
// without findings to show.
func endedEarly(scan api.CodeScan) bool {
	if scan.Status != api.CodeScanStatusComplete {
		return true
	}
	for _, warning := range scan.Warnings {
		if warning.Kind == api.ScanWarningRunUnfinished {
			return true
		}
	}
	return false
}
