package scan

import (
	"context"
	"errors"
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
	List(categories ...api.ScanCategory) ([]ScannerMeta, error)
	RunBest(ctx context.Context, categories []api.ScanCategory, req ScanRequest) (*scanoutput.Result, error)
}

// ProjectScannerRegistry resolves project scanner selection.
type ProjectScannerRegistry interface {
	CodeScannerRegistry
	ListForProject(ctx context.Context, projectDir string, categories ...api.ScanCategory) ([]ScannerMeta, error)
}

// ErrSelectionUnread means that which scanners are selected could not be read,
// which is not the same as none being selected.
var ErrSelectionUnread = errors.New("scanner selection could not be read")

// Project-aware registries resolve project selection; other registries use device selection.
func ListSelectedScanners(ctx context.Context, registry CodeScannerRegistry, projectDir string, categories ...api.ScanCategory) ([]ScannerMeta, error) {
	list := registry.List
	if projectRegistry, ok := registry.(ProjectScannerRegistry); ok {
		list = func(categories ...api.ScanCategory) ([]ScannerMeta, error) {
			return projectRegistry.ListForProject(ctx, projectDir, categories...)
		}
	}
	selected, err := list(categories...)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSelectionUnread, err)
	}
	return selected, nil
}

// SelectedScannerIDs names the scanners a new pass of projectDir would use.
func SelectedScannerIDs(ctx context.Context, registry CodeScannerRegistry, projectDir string) ([]string, error) {
	selected, err := ListSelectedScanners(ctx, registry, projectDir)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(selected))
	for _, scanner := range selected {
		ids = append(ids, scanner.ID)
	}
	return ids, nil
}

// SelectedScannerContract resolves the selected scanner definition.
func SelectedScannerContract(ctx context.Context, registry CodeScannerRegistry, projectDir, scannerID string, categories ...api.ScanCategory) (scancatalog.ScannerContract, error) {
	id := strings.TrimSpace(scannerID)
	selected, err := ListSelectedScanners(ctx, registry, projectDir, categories...)
	if err != nil {
		return scancatalog.ScannerContract{}, err
	}
	if id == "" && len(selected) == 1 {
		id = selected[0].ID
	}
	if id == "" {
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
	return scancatalog.ScannerContract{}, scancatalog.NewConfigFaultError(
		id, scancatalog.ConfigFaultScannerNotSelected,
		fmt.Sprintf("scanner contract: %q is not selected", id), nil,
	)
}
