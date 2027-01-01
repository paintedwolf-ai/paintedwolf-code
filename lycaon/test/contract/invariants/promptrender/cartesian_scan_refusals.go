package promptrender

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// scanRefusal is one code that both a scan tool and a query of the scan
// relations raise.
type scanRefusal struct {
	code  policycode.Code
	tools []string
	data  map[string]any
}

func scanRefusals() []scanRefusal {
	one := map[string]any{"scan_id": "scan-1", "status": "running"}
	pair := map[string]any{"scan_old_status": "complete", "scan_new_status": "running"}
	out := []scanRefusal{
		{code: policycode.ScanNotFound, tools: []string{"scan_query", "scan_summary", "scan_pack"}, data: one},
		{code: policycode.ScanNotComplete, tools: []string{"scan_query", "scan_summary", "scan_pack"}, data: one},
		{code: policycode.ScanPassNotFound, tools: []string{"scan_summary", "scan_pack"}, data: map[string]any{"pass_id": "pass-1"}},
	}
	for _, code := range []policycode.Code{
		policycode.ScanCompareCoverageIncomplete, policycode.ScanCompareDefinitionMismatch, policycode.ScanCompareFingerprintSchemeMismatch,
		policycode.ScanCompareNewNotFound, policycode.ScanCompareNotComplete, policycode.ScanCompareOldNotFound,
		policycode.ScanCompareProjectMismatch, policycode.ScanCompareSameScan, policycode.ScanCompareScannerMismatch,
	} {
		out = append(out, scanRefusal{code: code, tools: []string{"scan_compare"}, data: pair})
	}
	return out
}

var (
	scanToolNames     = regexp.MustCompile(`\bscan_(?:compare|pack|query|summary|list)\b`)
	scanRelationNames = regexp.MustCompile(`\bscan_[a-z_]+\b`)
)

// namesScanRelation reports whether the text names a relation of the catalog.
func namesScanRelation(text string) bool {
	for _, word := range scanRelationNames.FindAllString(text, -1) {
		if _, ok := recordrelations.Lookup(word); ok {
			return true
		}
	}
	return false
}

// runScanRefusals delivers each code by every way that raises it. The refusal
// speaks of the way that was used, never of the other one. The error names the
// first fault of each code and way.
func runScanRefusals(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	reached := map[string]bool{}
	var faults []error
	recipients := make([]oarproducers.RefusalRecipient, len(cells))
	for i, cell := range cells {
		recipients[i] = cell.RefusalRecipient()
	}
	for _, refusal := range scanRefusals() {
		for _, tool := range append([]string{"command"}, refusal.tools...) {
			queried := tool == "command"
			for i, cell := range cells {
				if cell.Reach.Status(tool) != toolreach.Callable {
					continue
				}
				reached[tool] = true
				rejection := &toolrejection.ToolReject{Code: refusal.code, Data: refusal.data}
				if queried {
					cause := &scan.DrilldownReject{Code: refusal.code, Data: refusal.data}
					rejection = projectpaths.DatabaseStop(shell.RecordsCoded, &shell.StatementError{Index: 1, Err: cause}, shell.Result{Status: 1})
				}
				rejectionID := fmt.Sprintf("scan/%s/%s", refusal.code, tool)
				obs := h.ObserveRejectedToolOnce(ctx, cell, recipients[i], rejectionID, tool, nil, rejection)
				label := fmt.Sprintf("scan/%s/%s/%s", refusal.code, tool, cell.Label)
				if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Code != refusal.code.String() || obs.Historical == "" {
					faults = append(faults, fmt.Errorf("%s: the refusal lost its text: %+v", label, obs))
					break
				}
				if queried && scanToolNames.MatchString(obs.Body) || !queried && namesScanRelation(obs.Body) {
					faults = append(faults, fmt.Errorf("%s: the refusal speaks of the other way: %s", label, obs.Body))
					break
				}
				sum.Violations = append(sum.Violations, EvaluateDeliveredRefusalForTest(s, label, obs, cell.Auth, cell.Mode, cell.Posture, nil)...)
			}
		}
	}
	for _, tool := range []string{"command", "scan_compare", "scan_pack", "scan_query", "scan_summary"} {
		if !reached[tool] {
			faults = append(faults, fmt.Errorf("no cell can call %s", tool))
		}
	}
	return errors.Join(faults...)
}
