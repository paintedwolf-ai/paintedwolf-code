package scan

import (
	"context"
	"errors"
	"time"

	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/pkg/api"
)

// ScanRequest is input for a code scan run.
type ScanRequest struct {
	// ProjectDir is a physical path: engines report paths from the folder they
	// run in, and results are related to this one.
	ProjectDir string
	Categories []api.ScanCategory
	ScannerID  string
	Paths      []string
	// FileTimeout bounds the time an engine that reads files one at a time
	// spends on one of them; a file over it is reported as unscanned rather
	// than stalling the invocation. Zero leaves the engine's own limits.
	FileTimeout time.Duration
}

// ScannerMeta describes a registered scanner.
type ScannerMeta struct {
	ID         string
	Categories []api.ScanCategory
	Name       string
	Contract   scancatalog.ScannerContract
}

// CodeScanner runs one code analysis engine.
type CodeScanner interface {
	ID() string
	Categories() []api.ScanCategory
	Run(ctx context.Context, req ScanRequest) (*scanoutput.Result, error)
}

// CodeScannerRegistry registers and runs code scanners for host-initiated gate scans.
type CodeScannerRegistry interface {
	Register(s CodeScanner) error
	Get(id string) (CodeScanner, error)
	// List returns the device's selection.
	List(categories ...api.ScanCategory) ([]ScannerMeta, error)
	RunBest(ctx context.Context, categories []api.ScanCategory, req ScanRequest) (*scanoutput.Result, error)
}

// ProjectScannerRegistry resolves project scanner selection.
type ProjectScannerRegistry interface {
	CodeScannerRegistry
	SelectForProject(ctx context.Context, projectDir string, categories ...api.ScanCategory) Selection
}

// ErrSelectionUnread means that it is not known which scanners are selected.
var ErrSelectionUnread = errors.New("the selected scanners are not known")

// SelectedScannerIDs names the scanners a new pass of projectDir would use.
func SelectedScannerIDs(ctx context.Context, registry CodeScannerRegistry, projectDir string) ([]string, error) {
	selection, err := RequireSelectedScanners(ctx, registry, projectDir)
	if err != nil {
		return nil, err
	}
	if selection.unread != nil {
		return nil, ErrSelectionUnread
	}
	scanners := selection.Scanners(LogUnreadSelection(ctx, projectDir))
	ids := make([]string, 0, len(scanners))
	for _, scanner := range scanners {
		ids = append(ids, scanner.ID)
	}
	return ids, nil
}
