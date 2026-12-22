package scan

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// PassProof binds one root's host-computed scan total, comparison, or
// accounting answer to the exact operation, host result digest, scope,
// audience, pass, baseline, inventory revision, and coverage that produced it.
type PassProof struct {
	Operation         string
	ResultDigest      string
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

// GateExpectation names the exact host operation, audience, baseline,
// inventory revision, and optional expected per-root result digests that a
// project-wide workflow gate requires.
type GateExpectation struct {
	Operation           string
	Audience            string
	BaselineScanID      string
	InventoryRevision   string
	ExpectedRootResults map[string]string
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

// ComputeResultDigest hashes the canonical host-computed answer lines for an
// operation so a proof cannot be detached from the answer it certifies.
func ComputeResultDigest(operation string, canonicalRows ...string) string {
	h := sha256.New()
	fmt.Fprintf(h, "op=%d:%s;n=%d;", len(operation), operation, len(canonicalRows))
	for _, row := range canonicalRows {
		fmt.Fprintf(h, "%d:%s;", len(row), row)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ComputeProofDigest hashes the canonical proof fields so a workflow gate can
// verify that a proof was minted by the host for the exact answer, scope, and revision.
func ComputeProofDigest(p PassProof) string {
	h := sha256.New()
	write := func(k, v string) {
		fmt.Fprintf(h, "%s=%d:%s;", k, len(v), v)
	}
	write("operation", p.Operation)
	write("result_digest", p.ResultDigest)
	write("audience", p.Audience)
	write("pass_id", p.PassID)
	write("root_id", p.RootID)
	write("incarnation", p.RootIncarnation)
	write("baseline", p.BaselineScanID)
	write("inventory_revision", p.InventoryRevision)
	write("scope_complete", proofBoolToken(p.ScopeComplete))
	write("withheld", proofBoolToken(p.Withheld))
	write("is_subtotal", proofBoolToken(p.IsSubtotal))
	return hex.EncodeToString(h.Sum(nil))
}

func proofBoolToken(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// VerifyProjectWideGate checks that every frozen required root of pass has
// exactly one complete, unwithheld, non-subtotal host proof bound to the
// expected operation, host result digest, audience, pass, baseline, and
// inventory revision. Substituted, duplicate, missing, or agent-computed
// evidence is rejected.
func VerifyProjectWideGate(pass PassRecord, proofs []PassProof, expected GateExpectation) error {
	if strings.TrimSpace(pass.PassID) == "" || len(pass.RequiredRoots) == 0 {
		return &GateProofError{Reason: "no_required_roots"}
	}
	if !pass.Complete {
		return &GateProofError{Reason: "pass_incomplete"}
	}
	requiredByID := make(map[string]RequiredRoot, len(pass.RequiredRoots))
	for _, req := range pass.RequiredRoots {
		requiredByID[req.RootID] = req
	}
	byRoot := make(map[string]PassProof, len(proofs))
	for _, p := range proofs {
		if _, wanted := requiredByID[p.RootID]; !wanted {
			return &GateProofError{Reason: "unexpected_root_proof", RootID: p.RootID}
		}
		if _, dup := byRoot[p.RootID]; dup {
			return &GateProofError{Reason: "duplicate_root_proof", RootID: p.RootID}
		}
		if strings.TrimSpace(p.Operation) == "" || strings.TrimSpace(p.ResultDigest) == "" {
			return &GateProofError{Reason: "empty_result_digest", RootID: p.RootID}
		}
		if expected.Operation != "" && p.Operation != expected.Operation {
			return &GateProofError{Reason: "operation_mismatch", RootID: p.RootID}
		}
		if p.Digest == "" || p.Digest != ComputeProofDigest(p) {
			return &GateProofError{Reason: "invalid_digest", RootID: p.RootID}
		}
		if wantResult, ok := expected.ExpectedRootResults[p.RootID]; ok && p.ResultDigest != wantResult {
			return &GateProofError{Reason: "result_digest_mismatch", RootID: p.RootID}
		}
		if p.Audience != expected.Audience {
			return &GateProofError{Reason: "audience_mismatch", RootID: p.RootID}
		}
		if p.PassID != pass.PassID {
			return &GateProofError{Reason: "pass_mismatch", RootID: p.RootID}
		}
		if expected.BaselineScanID != "" && p.BaselineScanID != expected.BaselineScanID {
			return &GateProofError{Reason: "baseline_mismatch", RootID: p.RootID}
		}
		if expected.InventoryRevision != "" && p.InventoryRevision != expected.InventoryRevision {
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
