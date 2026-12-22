package records

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// RequiredRoot identifies one root frozen into a scan pass at start time.
// Detaching or hiding a root never removes it from a pass's required roots.
type RequiredRoot struct {
	RootID      string `json:"root_id"`
	Incarnation string `json:"incarnation"`
}

// PassRecord is the host's authoritative record of one scan pass.
type PassRecord struct {
	PassID        string
	StartedAt     string
	RequiredRoots []RequiredRoot
	State         string // running | settled
	Complete      bool
}

// Proof binds one root's host-computed scan total, comparison, or accounting
// answer to the exact scope, audience, pass, baseline, inventory revision, and
// coverage that produced it.
type Proof struct {
	Audience          string
	PassID            string
	RootID            string
	RootIncarnation   string
	BaselineScanID    string
	InventoryRevision string
	ScopeComplete     bool
	Withheld          bool
	IsSubtotal        bool
	Digest            string
}

// ComputeProofDigest hashes the canonical proof fields so a workflow gate can
// verify that a proof was minted by the host for the exact scope and revision.
func ComputeProofDigest(p Proof) string {
	h := sha256.New()
	write := func(k, v string) {
		fmt.Fprintf(h, "%s=%d:%s;", k, len(v), v)
	}
	write("audience", p.Audience)
	write("pass_id", p.PassID)
	write("root_id", p.RootID)
	write("incarnation", p.RootIncarnation)
	write("baseline", p.BaselineScanID)
	write("inventory_revision", p.InventoryRevision)
	write("scope_complete", boolToken(p.ScopeComplete))
	write("withheld", boolToken(p.Withheld))
	write("is_subtotal", boolToken(p.IsSubtotal))
	return hex.EncodeToString(h.Sum(nil))
}

func boolToken(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// GateProofError describes why a set of per-root proofs does not satisfy a
// project-wide workflow gate.
type GateProofError struct {
	Reason string
	RootID string
}

func (e *GateProofError) Error() string {
	if e.RootID != "" {
		return fmt.Sprintf("scan gate proof invalid (%s) for root %s", e.Reason, e.RootID)
	}
	return fmt.Sprintf("scan gate proof invalid (%s)", e.Reason)
}

// ScanAccountingNotInWorkflowCode is emitted when scan_accounting() is queried
// outside an active workflow run.
const ScanAccountingNotInWorkflowCode = "SCAN_ACCOUNTING_NOT_IN_WORKFLOW"

// AccountingNotInWorkflowError is a typed coded error for scan_accounting()
// outside an active workflow run.
type AccountingNotInWorkflowError struct{}

func (e *AccountingNotInWorkflowError) Error() string { return ScanAccountingNotInWorkflowCode }
func (e *AccountingNotInWorkflowError) RejectCode() string {
	return ScanAccountingNotInWorkflowCode
}
func (e *AccountingNotInWorkflowError) RejectData() map[string]any {
	return map[string]any{"reason": "no_active_workflow_run"}
}

// ErrScanAccountingNotInWorkflow is returned when scan_accounting() is
// queried outside an active workflow run.
var ErrScanAccountingNotInWorkflow error = &AccountingNotInWorkflowError{}

// VerifyProjectWideGate checks that every frozen required root of pass has a
// complete, unwithheld, non-subtotal host proof matching the expected audience,
// pass, comparison baseline, and inventory revision. Agent-computed aggregates
// have no valid host proof digest and fail verification.
func VerifyProjectWideGate(pass PassRecord, proofs []Proof, audience, baselineScanID, inventoryRevision string) error {
	if strings.TrimSpace(pass.PassID) == "" || len(pass.RequiredRoots) == 0 {
		return &GateProofError{Reason: "no_required_roots"}
	}
	if !pass.Complete {
		return &GateProofError{Reason: "pass_incomplete"}
	}
	byRoot := make(map[string]Proof, len(proofs))
	for _, p := range proofs {
		if p.Digest == "" || p.Digest != ComputeProofDigest(p) {
			return &GateProofError{Reason: "invalid_digest", RootID: p.RootID}
		}
		if p.Audience != audience {
			return &GateProofError{Reason: "audience_mismatch", RootID: p.RootID}
		}
		if p.PassID != pass.PassID {
			return &GateProofError{Reason: "pass_mismatch", RootID: p.RootID}
		}
		if baselineScanID != "" && p.BaselineScanID != baselineScanID {
			return &GateProofError{Reason: "baseline_mismatch", RootID: p.RootID}
		}
		if inventoryRevision != "" && p.InventoryRevision != inventoryRevision {
			return &GateProofError{Reason: "inventory_revision_mismatch", RootID: p.RootID}
		}
		if p.Withheld {
			return &GateProofError{Reason: "withheld_scope", RootID: p.RootID}
		}
		if !p.ScopeComplete || p.IsSubtotal {
			return &GateProofError{Reason: "partial_scope", RootID: p.RootID}
		}
		byRoot[p.RootID] = p
	}
	for _, req := range pass.RequiredRoots {
		p, ok := byRoot[req.RootID]
		if !ok {
			return &GateProofError{Reason: "missing_root_proof", RootID: req.RootID}
		}
		if req.Incarnation != "" && p.RootIncarnation != req.Incarnation {
			return &GateProofError{Reason: "incarnation_mismatch", RootID: req.RootID}
		}
	}
	return nil
}
