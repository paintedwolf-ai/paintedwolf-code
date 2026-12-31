package extpacks

import "context"

// ScannerRequirementChecker says why a required scanner is not there for a
// scope, or nothing when it is.
type ScannerRequirementChecker interface {
	UnmetScanner(ctx context.Context, projectID, scannerID string) string
}

func unmetScanner(ctx context.Context, scanners ScannerRequirementChecker, projectID, scannerID string) string {
	if scanners == nil {
		return "this host has no scanners"
	}
	return scanners.UnmetScanner(ctx, projectID, scannerID)
}
