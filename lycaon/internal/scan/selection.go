package scan

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/pkg/api"
)

// SelectionState says whether a project selects a scanner.
type SelectionState int

const (
	// SelectionNotKnown means that the selection can't be read, and the scanner
	// was not selected when it last could.
	SelectionNotKnown SelectionState = iota
	ScannerSelected
	ScannerNotSelected
)

// Selection is which scanners a project selects. While that can't be read, it
// holds the last ones known and the cause.
type Selection struct {
	scanners []ScannerMeta
	unread   *scancatalog.UnreadSelectionError
}

// ReadSelection is a selection that could be read.
func ReadSelection(scanners []ScannerMeta) Selection {
	return Selection{scanners: scanners}
}

// UnreadSelection is a selection that can't be read, with the last scanners known.
func UnreadSelection(last []ScannerMeta, cause error) Selection {
	return Selection{scanners: last, unread: &scancatalog.UnreadSelectionError{Cause: cause}}
}

// Scanners returns the scanners to work with. While the selection can't be read,
// unread receives the cause first.
func (s Selection) Scanners(unread func(*scancatalog.UnreadSelectionError)) []ScannerMeta {
	if s.unread != nil {
		unread(s.unread)
	}
	return s.scanners
}

// ForCategories narrows a single selection without re-reading either catalog.
func (s Selection) ForCategories(categories []api.ScanCategory) Selection {
	if len(categories) == 0 {
		return s
	}
	var matched []ScannerMeta
	for _, scanner := range s.scanners {
		for _, category := range categories {
			if slices.Contains(scanner.Categories, category) {
				matched = append(matched, scanner)
				break
			}
		}
	}
	return Selection{scanners: matched, unread: s.unread}
}

// State answers for one scanner.
func (s Selection) State(scannerID string) SelectionState {
	switch {
	case slices.ContainsFunc(s.scanners, func(scanner ScannerMeta) bool { return scanner.ID == scannerID }):
		return ScannerSelected
	case s.unread != nil:
		return SelectionNotKnown
	default:
		return ScannerNotSelected
	}
}

// Select reads the selection. last names the scanners that were selected when it
// last could be read, and describe leaves out those the host can't offer.
func Select(ctx context.Context, reader *scancatalog.SelectionReader, projectDir string, last func(context.Context, string) ([]string, error), describe func(scancatalog.ScannerEntry) (ScannerMeta, bool)) Selection {
	cfg, unread := reader.Read(ctx, projectDir)
	var known []string
	if unread != nil && last != nil && strings.TrimSpace(projectDir) != "" {
		var err error
		if known, err = last(ctx, projectDir); err != nil {
			return UnreadSelection(nil, err)
		}
	}
	var scanners []ScannerMeta
	if cfg != nil {
		for _, entry := range cfg.Scanners {
			selected := entry.EnabledOrDefault()
			if unread != nil {
				selected = slices.Contains(known, entry.ID)
			}
			if !selected {
				continue
			}
			if scanner, ok := describe(entry); ok {
				scanners = append(scanners, scanner)
			}
		}
	}
	return Selection{scanners: scanners, unread: unread}
}

// SelectedScanners asks project-aware registries for the project's selection and
// others for the device's.
func SelectedScanners(ctx context.Context, registry CodeScannerRegistry, projectDir string, categories ...api.ScanCategory) Selection {
	if projectRegistry, ok := registry.(ProjectScannerRegistry); ok {
		return projectRegistry.SelectForProject(ctx, projectDir, categories...)
	}
	scanners, err := registry.List(categories...)
	if err != nil {
		return UnreadSelection(nil, err)
	}
	return ReadSelection(scanners)
}

// RequireSelectedScanners returns a selection with at least one scanner of the
// categories, or says why there is none.
func RequireSelectedScanners(ctx context.Context, registry CodeScannerRegistry, projectDir string, categories ...api.ScanCategory) (Selection, error) {
	selection := SelectedScanners(ctx, registry, projectDir, categories...)
	if len(selection.scanners) > 0 {
		return selection, nil
	}
	if selection.unread != nil {
		return Selection{}, selection.unread
	}
	return Selection{}, fmt.Errorf("%w %v", scancatalog.ErrNoScannerForCategories, categories)
}

// LogUnreadSelection records the cause where work goes on without a person or an
// agent waiting for its answer.
func LogUnreadSelection(ctx context.Context, projectDir string) func(*scancatalog.UnreadSelectionError) {
	return func(cause *scancatalog.UnreadSelectionError) {
		slog.WarnContext(ctx, "scanner selection unreadable; the last one stands", "component", "scan", "path", projectDir, "error", cause)
	}
}

// SelectedScannerContract resolves the selected scanner definition.
func SelectedScannerContract(ctx context.Context, registry CodeScannerRegistry, projectDir, scannerID string, categories ...api.ScanCategory) (scancatalog.ScannerContract, error) {
	id := strings.TrimSpace(scannerID)
	selection := SelectedScanners(ctx, registry, projectDir, categories...)
	if id == "" && len(selection.scanners) == 1 {
		id = selection.scanners[0].ID
	}
	if id == "" && (len(selection.scanners) > 0 || selection.unread == nil) {
		return scancatalog.ScannerContract{}, scancatalog.NewConfigFaultError(
			"", scancatalog.ConfigFaultInvalidContract,
			fmt.Sprintf("scanner contract: scanner id required for %d selected scanners", len(selection.scanners)), nil,
		)
	}
	switch selection.State(id) {
	case SelectionNotKnown:
		return scancatalog.ScannerContract{}, selection.unread
	case ScannerNotSelected:
		return scancatalog.ScannerContract{}, scancatalog.NewConfigFaultError(
			id, scancatalog.ConfigFaultScannerNotSelected,
			fmt.Sprintf("scanner contract: %q is not selected", id), nil,
		)
	case ScannerSelected:
	}
	contract := selection.contract(id)
	if !contract.Valid() {
		return scancatalog.ScannerContract{}, scancatalog.NewConfigFaultError(
			id, scancatalog.ConfigFaultInvalidContract,
			fmt.Sprintf("scanner contract: %q has no valid contract", id), nil,
		)
	}
	if contract.ScannerID != id {
		return scancatalog.ScannerContract{}, scancatalog.NewConfigFaultError(
			id, scancatalog.ConfigFaultInvalidContract,
			fmt.Sprintf("scanner contract: id %q does not match registry id %q", contract.ScannerID, id), nil,
		)
	}
	return contract, nil
}

// contract returns the scanner's definition as registered, valid or not.
func (s Selection) contract(scannerID string) scancatalog.ScannerContract {
	for _, scanner := range s.scanners {
		if scanner.ID == scannerID {
			return scanner.Contract
		}
	}
	return scancatalog.ScannerContract{}
}

// ScannerFaultIdentity identifies the definition behind a scanner's fault, so a
// changed definition clears it.
func ScannerFaultIdentity(ctx context.Context, registry CodeScannerRegistry, projectDir, scannerID string, categories ...api.ScanCategory) (string, error) {
	selection := SelectedScanners(ctx, registry, projectDir, categories...)
	switch selection.State(scannerID) {
	case SelectionNotKnown:
		return "", selection.unread
	case ScannerNotSelected:
		return "unselected:" + strings.TrimSpace(scannerID), nil
	case ScannerSelected:
	}
	contract := selection.contract(scannerID)
	if contract.Valid() && contract.ScannerID == scannerID {
		if _, fingerprint, err := scancatalog.ExecutionManifest(contract); err == nil {
			return "manifest:" + fingerprint, nil
		}
	}
	return "contract:" + contract.IdentityDigest(), nil
}
