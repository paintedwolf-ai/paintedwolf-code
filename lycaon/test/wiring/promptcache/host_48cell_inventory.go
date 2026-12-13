package promptcache

import (
	"encoding/json"
	"fmt"
)

// HostWorkloadCellOutcome classifies the verified execution outcome of one cell
// in the 48-cell host-driven prompt-cache workload matrix.
type HostWorkloadCellOutcome string

const (
	HostCellOutcomePassedPositive         HostWorkloadCellOutcome = "passed_positive"
	HostCellOutcomeExpectedPrePC07Refusal HostWorkloadCellOutcome = "expected_pre_pc07_refusal"
	HostCellOutcomeFailed                 HostWorkloadCellOutcome = "failed"
)

// HostWorkloadCompletionCounts tracks observed wire completions by producer role.
type HostWorkloadCompletionCounts struct {
	Coordinator int `json:"coordinator"`
	Workers     int `json:"workers"`
	Helpers     int `json:"helpers"`
}

// HostWorkloadReachedWork summarizes durable host-side work completed by a cell.
type HostWorkloadReachedWork struct {
	FilesRead            int `json:"files_read"`
	WorkerJobsCompleted  int `json:"worker_jobs_completed"`
	RestartBootsComplete int `json:"restart_boots_complete"`
}

// HostWorkloadRecallEvidence records independent verification of two-step recall
// recovery through durable SQLite storage and the next coordinator wire request.
type HostWorkloadRecallEvidence struct {
	Step1IndexOK           bool `json:"step1_index_ok"`
	Step2RecordOK          bool `json:"step2_record_ok"`
	SentinelVerifiedOnWire bool `json:"sentinel_verified_on_wire"`
	SourceVerified         bool `json:"source_verified"`
}

// HostWorkloadCellInventory is the structured per-cell report emitted by the
// 48-cell host-driven workload runner and archived by PC11 qualification.
type HostWorkloadCellInventory struct {
	CellID                string                       `json:"cell_id"`
	Workload              string                       `json:"workload"`
	WindowMode            string                       `json:"window_mode"`
	Route                 string                       `json:"route"`
	Outcome               HostWorkloadCellOutcome      `json:"outcome"`
	ActualHostCompletions HostWorkloadCompletionCounts `json:"actual_host_completions"`
	DeclaredPhysicalSends int                          `json:"declared_physical_sends"`
	ReachedWork           HostWorkloadReachedWork      `json:"reached_work"`
	RecallEvidence        HostWorkloadRecallEvidence   `json:"recall_evidence"`
	ExplicitCapProven     bool                         `json:"explicit_cap_proven"`
	RefusalReason         string                       `json:"refusal_reason,omitempty"`
}

// Host48CellInventorySummary aggregates all 48 host-driven cell inventories.
type Host48CellInventorySummary struct {
	TotalCells              int                         `json:"total_cells"`
	PassedPositive          int                         `json:"passed_positive"`
	ExpectedPrePC07Refusals int                         `json:"expected_pre_pc07_refusals"`
	Failed                  int                         `json:"failed"`
	Cells                   []HostWorkloadCellInventory `json:"cells"`
}

// BuildHost48CellInventorySummary summarizes per-cell inventories deterministically.
func BuildHost48CellInventorySummary(cells []HostWorkloadCellInventory) Host48CellInventorySummary {
	out := Host48CellInventorySummary{
		TotalCells: len(cells),
		Cells:      append([]HostWorkloadCellInventory(nil), cells...),
	}
	for _, c := range cells {
		switch c.Outcome {
		case HostCellOutcomePassedPositive:
			out.PassedPositive++
		case HostCellOutcomeExpectedPrePC07Refusal:
			out.ExpectedPrePC07Refusals++
		default:
			out.Failed++
		}
	}
	return out
}

// MarshalJSONSummary encodes the inventory summary as indented JSON for logs
// and PC11 qualification artifacts.
func (s Host48CellInventorySummary) MarshalJSONSummary() (string, error) {
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal host 48-cell inventory: %w", err)
	}
	return string(raw), nil
}

// ValidateComplete48Cells verifies that the inventory contains every unique
// expected (workload, window_mode, route) cell with no duplicates, no
// unexpected keys, and zero failed cells.
func (s Host48CellInventorySummary) ValidateComplete48Cells(
	expectedWorkloads, expectedWindowModes, expectedRoutes []string,
) error {
	expected := make(map[string]bool, len(expectedWorkloads)*len(expectedWindowModes)*len(expectedRoutes))
	for _, w := range expectedWorkloads {
		for _, wm := range expectedWindowModes {
			for _, r := range expectedRoutes {
				expected[fmt.Sprintf("%s/%s/%s", w, wm, r)] = true
			}
		}
	}
	seen := make(map[string]bool, len(s.Cells))
	for _, c := range s.Cells {
		key := fmt.Sprintf("%s/%s/%s", c.Workload, c.WindowMode, c.Route)
		if !expected[key] {
			return fmt.Errorf("unexpected host matrix cell %q", key)
		}
		if seen[key] {
			return fmt.Errorf("duplicate host matrix cell %q", key)
		}
		seen[key] = true
		if c.Outcome == HostCellOutcomeFailed {
			return fmt.Errorf("failed host matrix cell %q", key)
		}
	}
	if len(seen) != len(expected) {
		var missing []string
		for _, w := range expectedWorkloads {
			for _, wm := range expectedWindowModes {
				for _, r := range expectedRoutes {
					key := fmt.Sprintf("%s/%s/%s", w, wm, r)
					if !seen[key] {
						missing = append(missing, key)
					}
				}
			}
		}
		return fmt.Errorf("incomplete host matrix inventory: got %d/%d unique cells (missing %v)",
			len(seen), len(expected), missing)
	}
	return nil
}
