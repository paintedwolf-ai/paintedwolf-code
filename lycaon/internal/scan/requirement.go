package scan

import (
	"context"
	"fmt"
	"strings"

	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
)

// RequirementChecker answers whether an extension's scanner is there for a
// catalog scope.
type RequirementChecker struct {
	ModuleRoot string
	HomeDir    string
	// ProjectApplies reports whether a project's scanner file is trusted. Nil
	// trusts none.
	ProjectApplies func(ctx context.Context, projectDir string) (bool, error)
}

// UnmetScanner says why the scanner is not there, or nothing when it is. It
// receives the absolute project directory as projectID.
func (c RequirementChecker) UnmetScanner(ctx context.Context, projectID, scannerID string) string {
	scannerID = strings.TrimSpace(scannerID)
	const absent = "it is not enabled and runnable"
	if scannerID == "" || strings.TrimSpace(c.ModuleRoot) == "" {
		return absent
	}
	reader := &scancatalog.SelectionReader{ModuleRoot: c.ModuleRoot, HomeDir: c.HomeDir, ProjectApplies: c.ProjectApplies}
	selection := Select(ctx, reader, projectID, nil, func(entry scancatalog.ScannerEntry) (ScannerMeta, bool) {
		return ScannerMeta{ID: entry.ID}, strings.TrimSpace(entry.Driver) != scancatalog.DriverExternal || scancatalog.BinaryOnPath(entry.Command)
	})
	switch selection.State(scannerID) {
	case ScannerSelected:
		return ""
	case SelectionNotKnown:
		return fmt.Sprintf("the scanner selection is not known: %v", selection.unread)
	case ScannerNotSelected:
	}
	return absent
}
