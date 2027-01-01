package promptrender

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// scanRefusal is one code that a statement on the scan relations raises.
type scanRefusal struct {
	code policycode.Code
	data map[string]any
}

func scanRefusals() []scanRefusal {
	one := map[string]any{"scan_id": "scan-1", "status": "running"}
	pair := map[string]any{"scan_old_status": "complete", "scan_new_status": "running"}
	out := []scanRefusal{
		{code: policycode.ScanNotFound, data: one},
		{code: policycode.ScanNotComplete, data: one},
		{code: policycode.ScanPassNotFound, data: map[string]any{"pass_id": "pass-1"}},
	}
	for _, code := range []policycode.Code{
		policycode.ScanCompareCoverageIncomplete, policycode.ScanCompareDefinitionMismatch, policycode.ScanCompareFingerprintSchemeMismatch,
		policycode.ScanCompareNewNotFound, policycode.ScanCompareNotComplete, policycode.ScanCompareOldNotFound,
		policycode.ScanCompareProjectMismatch, policycode.ScanCompareSameScan, policycode.ScanCompareScannerMismatch,
	} {
		out = append(out, scanRefusal{code: code, data: pair})
	}
	return out
}

// runScanRefusals delivers each code as a stopped statement raises it. Cells
// run in parallel; the error names the first cell's fault of each code.
func runScanRefusals(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	queries := func(cell oarproducers.AuthCell) bool { return cell.Reach.Status("command") == toolreach.Callable }
	if !slices.ContainsFunc(cells, queries) {
		return errors.New("no cell can query the scan relations")
	}
	refusals := scanRefusals()
	faultsOf := make([][]error, len(cells))
	err := runCellSweeps(ctx, cells, sum, func(ctx context.Context, i int, cell oarproducers.AuthCell, part *CartesianSummary) error {
		faultsOf[i] = make([]error, len(refusals))
		if !queries(cell) {
			return nil
		}
		recipient := cell.RefusalRecipient()
		for r, refusal := range refusals {
			faultsOf[i][r] = deliverScanRefusal(ctx, s, h, cell, recipient, refusal, part)
		}
		return nil
	})
	if err != nil {
		return err
	}
	var faults []error
	for r := range refusals {
		for i := range cells {
			if faultsOf[i][r] != nil {
				faults = append(faults, faultsOf[i][r])
				break
			}
		}
	}
	return errors.Join(faults...)
}

func deliverScanRefusal(ctx context.Context, s *Stock, h *oarproducers.Harness, cell oarproducers.AuthCell, recipient oarproducers.RefusalRecipient, refusal scanRefusal, sum *CartesianSummary) error {
	cause := &scan.DrilldownReject{Code: refusal.code, Data: refusal.data}
	rejection := projectpaths.DatabaseStop(shell.RecordsCoded, &shell.StatementError{Index: 1, Err: cause}, shell.Result{Status: 1})
	obs := h.ObserveRejectedToolOnce(ctx, cell, recipient, fmt.Sprintf("scan/%s", refusal.code), "command", nil, rejection)
	label := fmt.Sprintf("scan/%s/%s", refusal.code, cell.Label)
	if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Code != refusal.code.String() || obs.Historical == "" {
		return fmt.Errorf("%s: the refusal lost its text: %+v", label, obs)
	}
	sum.Violations = append(sum.Violations, EvaluateDeliveredRefusalForTest(s, label, obs, cell.Auth, cell.Mode, cell.Posture, nil)...)
	return nil
}
