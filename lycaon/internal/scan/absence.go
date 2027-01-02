package scan

import (
	"slices"

	"github.com/lycaon/lycaon/pkg/api"
)

// Absence answers what one scan proves about the findings it did not report.
// Whatever treats a missing finding as gone asks it.
type Absence struct {
	// whole reports that the scan read all it was given: everything, or paths.
	whole bool
	paths []string
	files map[string]bool
}

// AbsenceOf forms the answer from a scan's coverage. Files names what an
// incomplete scan still read in full; nil proves nothing beyond the coverage.
func AbsenceOf(scan *api.CodeScan, coverage api.ScanCoverageStatus, files map[string]bool) Absence {
	absence := Absence{whole: coverageProvesAbsence(scan.TargetKind, coverage), files: files}
	if scan.TargetKind == api.ScanTargetPaths {
		absence.paths = NormalizeScanPaths(slices.Concat(scan.TargetPaths, scan.DeletedPaths))
		absence.whole = absence.whole && len(absence.paths) > 0
	}
	return absence
}

// Empty reports that the scan proves nothing about any finding.
func (a Absence) Empty() bool { return !a.whole && len(a.files) == 0 }

// Proves reports whether the finding would have been reported if it were
// still there.
func (a Absence) Proves(finding api.SecurityFinding) bool {
	if a.whole && a.paths == nil {
		return true
	}
	files := FindingFiles(finding)
	return len(files) > 0 && len(a.Unread(finding)) == 0
}

// Unread names the finding's files that the scan did not read in full.
func (a Absence) Unread(finding api.SecurityFinding) []string {
	return slices.DeleteFunc(FindingFiles(finding), func(file string) bool {
		return a.files[file] || (a.whole && (a.paths == nil || pathWithin(file, a.paths)))
	})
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

// EndedEarly reports whether a scan has no complete run behind it, with or
// without findings to show.
func EndedEarly(scan api.CodeScan) bool {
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
