package scan

import (
	"context"
	"fmt"
	"strings"
	"time"

	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/pkg/api"
)

// ScanRequest is input for a code scan run.
type ScanRequest struct {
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
	// List returns the selected scanners. An error says that more may be
	// selected than could be read.
	List(categories ...api.ScanCategory) ([]ScannerMeta, error)
	RunBest(ctx context.Context, categories []api.ScanCategory, req ScanRequest) (*scanoutput.Result, error)
}

// ProjectScannerRegistry resolves project scanner selection.
type ProjectScannerRegistry interface {
	CodeScannerRegistry
	ListForProject(ctx context.Context, projectDir string, categories ...api.ScanCategory) ([]ScannerMeta, error)
}

// ListSelectedScanners asks project-aware registries for the project's selection
// and others for the device's. With an error, a scanner that is missing from the
// list may still be selected.
func ListSelectedScanners(ctx context.Context, registry CodeScannerRegistry, projectDir string, categories ...api.ScanCategory) ([]ScannerMeta, error) {
	if projectRegistry, ok := registry.(ProjectScannerRegistry); ok {
		return projectRegistry.ListForProject(ctx, projectDir, categories...)
	}
	return registry.List(categories...)
}

// RequireSelectedScanners returns at least one selected scanner of the
// categories, or says why there is none.
func RequireSelectedScanners(ctx context.Context, registry CodeScannerRegistry, projectDir string, categories ...api.ScanCategory) ([]ScannerMeta, error) {
	selected, err := ListSelectedScanners(ctx, registry, projectDir, categories...)
	if len(selected) > 0 {
		return selected, nil
	}
	if err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("%w %v", scancatalog.ErrNoScannerForCategories, categories)
}

// SelectedScannerContract resolves the selected scanner definition.
func SelectedScannerContract(ctx context.Context, registry CodeScannerRegistry, projectDir, scannerID string, categories ...api.ScanCategory) (scancatalog.ScannerContract, error) {
	id := strings.TrimSpace(scannerID)
	selected, unread := ListSelectedScanners(ctx, registry, projectDir, categories...)
	if id == "" && len(selected) == 1 && unread == nil {
		id = selected[0].ID
	}
	if id == "" && unread == nil {
		return scancatalog.ScannerContract{}, scancatalog.NewConfigFaultError(
			"", scancatalog.ConfigFaultInvalidContract,
			fmt.Sprintf("scanner contract: scanner id required for %d selected scanners", len(selected)), nil,
		)
	}
	for _, meta := range selected {
		if meta.ID != id {
			continue
		}
		if !meta.Contract.Valid() {
			return scancatalog.ScannerContract{}, scancatalog.NewConfigFaultError(
				id, scancatalog.ConfigFaultInvalidContract,
				fmt.Sprintf("scanner contract: %q has no valid contract", id), nil,
			)
		}
		if meta.Contract.ScannerID != meta.ID {
			return scancatalog.ScannerContract{}, scancatalog.NewConfigFaultError(
				id, scancatalog.ConfigFaultInvalidContract,
				fmt.Sprintf("scanner contract: id %q does not match registry id %q", meta.Contract.ScannerID, meta.ID), nil,
			)
		}
		return meta.Contract, nil
	}
	if unread != nil {
		return scancatalog.ScannerContract{}, unread
	}
	return scancatalog.ScannerContract{}, scancatalog.NewConfigFaultError(
		id, scancatalog.ConfigFaultScannerNotSelected,
		fmt.Sprintf("scanner contract: %q is not selected", id), nil,
	)
}
