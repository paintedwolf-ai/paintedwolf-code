package scan

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// ErrCorruptPassRoots is returned when a pass's frozen required_roots_json is
// malformed or contains empty or contradictory root entries.
var ErrCorruptPassRoots = errors.New("corrupt scan pass required roots")

// PassCompletionAudience identifies host-level root completion proofs persisted
// independently of any bound session/workflow recipient.
const PassCompletionAudience = "host:pass_completion"

// RequiredRoot identifies one logical project root frozen into a scan pass at
// start time. Physical filesystem paths are never used as root IDs.
type RequiredRoot struct {
	RootID      string `json:"root_id"`
	Incarnation string `json:"incarnation"`
}

// PassRecord is the durable host record of one scan pass and its frozen
// required roots.
type PassRecord struct {
	PassID         string
	StartedAt      string
	StartOrder     int64
	RequiredRoots  []RequiredRoot
	HasFrozenRoots bool
	State          string // running | settled
	Complete       bool
}

// PassRootProof records one root's durable proof completion state for a pass.
type PassRootProof struct {
	PassID            string
	RootID            string
	Incarnation       string
	Operation         string
	ResultDigest      string
	InventoryRevision string
	Audience          string
	Complete          bool
	Withheld          bool
	ProofDigest       string
	RecordedAt        string
}

// ValidateRequiredRoots checks and normalizes a pass's required roots without
// ever substituting a physical filesystem path for a root ID.
func ValidateRequiredRoots(roots []RequiredRoot) ([]RequiredRoot, error) {
	seen := make(map[string]RequiredRoot, len(roots))
	for _, r := range roots {
		id := strings.TrimSpace(r.RootID)
		inc := strings.TrimSpace(r.Incarnation)
		if id == "" {
			return nil, fmt.Errorf("%w: empty root_id", ErrCorruptPassRoots)
		}
		if prev, exists := seen[id]; exists {
			if prev.Incarnation != inc {
				return nil, fmt.Errorf("%w: contradictory incarnations for root %q (%q vs %q)", ErrCorruptPassRoots, id, prev.Incarnation, inc)
			}
			continue
		}
		seen[id] = RequiredRoot{RootID: id, Incarnation: inc}
	}
	out := make([]RequiredRoot, 0, len(seen))
	for _, r := range seen {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b RequiredRoot) int { return cmp.Compare(a.RootID, b.RootID) })
	return out, nil
}

// NextStartOrder allocates the next durable monotonic pass start order.
func (s *FullPassStore) NextStartOrder(ctx context.Context) (int64, error) {
	if s == nil || s.tx.db == nil {
		return 1, nil
	}
	var next int64
	if err := s.tx.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(start_order), 0) + 1 FROM security_full_passes`).Scan(&next); err != nil {
		return 0, err
	}
	return next, nil
}

// RequiredRootsEqual reports whether a and b describe the exact same set of
// frozen required roots and incarnations (independent of slice order).
func RequiredRootsEqual(a, b []RequiredRoot) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	am := make(map[string]string, len(a))
	for _, r := range a {
		am[r.RootID] = r.Incarnation
	}
	for _, r := range b {
		inc, ok := am[r.RootID]
		if !ok || inc != r.Incarnation {
			return false
		}
	}
	return true
}

// RequiredRootsForPass loads and validates the frozen required roots for passID.
func (s *FullPassStore) RequiredRootsForPass(ctx context.Context, passID string) ([]RequiredRoot, bool, error) {
	if s == nil || s.tx.db == nil || strings.TrimSpace(passID) == "" {
		return nil, false, nil
	}
	var raw string
	err := s.tx.db.QueryRowContext(ctx, `SELECT required_roots_json FROM security_full_passes WHERE id = ?`, strings.TrimSpace(passID)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var parsed []RequiredRoot
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, false, fmt.Errorf("%w: pass %s: %v", ErrCorruptPassRoots, passID, err)
	}
	validated, err := ValidateRequiredRoots(parsed)
	if err != nil {
		return nil, false, fmt.Errorf("pass %s: %w", passID, err)
	}
	return validated, len(validated) > 0, nil
}

// RecordPassRootProof persists one root's proof completion state for passID.
func (s *FullPassStore) RecordPassRootProof(ctx context.Context, proof PassRootProof) error {
	if s == nil || s.tx.db == nil {
		return nil
	}
	recordedAt := strings.TrimSpace(proof.RecordedAt)
	if recordedAt == "" {
		recordedAt = timelayout.Format(time.Now().UTC())
	}
	op := strings.TrimSpace(proof.Operation)
	if op == "" {
		op = "scan_totals_for_pass"
	}
	complete := 0
	if proof.Complete {
		complete = 1
	}
	withheld := 0
	if proof.Withheld {
		withheld = 1
	}
	_, err := s.tx.db.ExecContext(ctx, `
		INSERT INTO scan_pass_root_proofs (pass_id, root_id, incarnation, operation, result_digest, inventory_revision, audience, complete, withheld, proof_digest, recorded_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (pass_id, root_id, audience) DO UPDATE SET
			incarnation = excluded.incarnation,
			operation = excluded.operation,
			result_digest = excluded.result_digest,
			inventory_revision = excluded.inventory_revision,
			complete = excluded.complete,
			withheld = excluded.withheld,
			proof_digest = excluded.proof_digest,
			recorded_at = excluded.recorded_at`,
		strings.TrimSpace(proof.PassID), strings.TrimSpace(proof.RootID), strings.TrimSpace(proof.Incarnation),
		op, strings.TrimSpace(proof.ResultDigest), strings.TrimSpace(proof.InventoryRevision), strings.TrimSpace(proof.Audience),
		complete, withheld, strings.TrimSpace(proof.ProofDigest), recordedAt)
	return err
}

// ListPassRootProofs returns all durably recorded per-root proofs for passID.
func (s *FullPassStore) ListPassRootProofs(ctx context.Context, passID string) ([]PassRootProof, error) {
	if s == nil || s.tx.db == nil {
		return nil, nil
	}
	rows, err := s.tx.db.QueryContext(ctx, `
		SELECT pass_id, root_id, incarnation, operation, result_digest, inventory_revision, audience, complete, withheld, proof_digest, recorded_at
		FROM scan_pass_root_proofs
		WHERE pass_id = ?
		ORDER BY root_id, audience`, strings.TrimSpace(passID))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []PassRootProof
	for rows.Next() {
		var p PassRootProof
		var comp, wh int
		if err := rows.Scan(&p.PassID, &p.RootID, &p.Incarnation, &p.Operation, &p.ResultDigest, &p.InventoryRevision, &p.Audience, &comp, &wh, &p.ProofDigest, &p.RecordedAt); err != nil {
			return nil, err
		}
		p.Complete = comp == 1
		p.Withheld = wh == 1
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListPassesForRoot returns durable scan passes whose frozen required_roots
// include rootID, ordered started_at DESC, start_order DESC, pass_id DESC.
func (s *FullPassStore) ListPassesForRoot(ctx context.Context, rootID string) ([]PassRecord, error) {
	all, err := s.ListAllPasses(ctx)
	if err != nil {
		return nil, err
	}
	rootID = strings.TrimSpace(rootID)
	if rootID == "" {
		return nil, nil
	}
	var out []PassRecord
	for _, p := range all {
		for _, rr := range p.RequiredRoots {
			if rr.RootID == rootID {
				out = append(out, p)
				break
			}
		}
	}
	return out, nil
}

// ListAllPasses returns every durable scan pass with its frozen required roots.
// Corrupt or contradictory required_roots_json fails closed with ErrCorruptPassRoots.
// Historical rows lacking frozen required roots stay incomplete and never
// synthesize a physical path as a root ID.
func (s *FullPassStore) ListAllPasses(ctx context.Context) ([]PassRecord, error) {
	if s == nil || s.tx.db == nil {
		return nil, nil
	}
	rows, err := s.tx.db.QueryContext(ctx, `
		SELECT id, scanners_json, requested_at, started_at, required_roots_json, start_order
		FROM security_full_passes
		ORDER BY CASE WHEN started_at != '' THEN started_at ELSE requested_at END DESC, start_order DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type rawPass struct {
		id           string
		scannersJSON string
		requestedAt  string
		startedAt    string
		rootsJSON    string
		startOrder   int64
	}
	var raw []rawPass
	for rows.Next() {
		var r rawPass
		if err := rows.Scan(&r.id, &r.scannersJSON, &r.requestedAt, &r.startedAt, &r.rootsJSON, &r.startOrder); err != nil {
			return nil, err
		}
		raw = append(raw, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]PassRecord, 0, len(raw))
	for _, r := range raw {
		var parsed []RequiredRoot
		if err := json.Unmarshal([]byte(r.rootsJSON), &parsed); err != nil {
			return nil, fmt.Errorf("%w: pass %s: %v", ErrCorruptPassRoots, r.id, err)
		}
		reqRoots, err := ValidateRequiredRoots(parsed)
		if err != nil {
			return nil, fmt.Errorf("pass %s: %w", r.id, err)
		}
		started := r.startedAt
		if started == "" {
			started = r.requestedAt
		}
		hasFrozen := len(reqRoots) > 0
		state, complete, err := s.evaluatePassState(ctx, r.id, r.scannersJSON, reqRoots)
		if err != nil {
			return nil, err
		}
		out = append(out, PassRecord{
			PassID:         r.id,
			StartedAt:      started,
			StartOrder:     r.startOrder,
			RequiredRoots:  reqRoots,
			HasFrozenRoots: hasFrozen,
			State:          state,
			Complete:       complete,
		})
	}
	return out, nil
}

func (s *FullPassStore) evaluatePassState(ctx context.Context, passID, scannersJSON string, reqRoots []RequiredRoot) (string, bool, error) {
	proofs, err := s.ListPassRootProofs(ctx, passID)
	if err != nil {
		return "", false, err
	}
	proofByRoot := make(map[string]PassRootProof, len(proofs))
	for _, pr := range proofs {
		prev, exists := proofByRoot[pr.RootID]
		if !exists || pr.Audience == PassCompletionAudience ||
			(prev.Audience != PassCompletionAudience && (!prev.Complete || prev.Withheld) && (pr.Complete && !pr.Withheld)) {
			proofByRoot[pr.RootID] = pr
		}
	}
	scans, err := s.tx.queries.ListFullPassScans(ctx, passID)
	if err != nil && err != sql.ErrNoRows {
		return "", false, err
	}
	anyRunning := false
	for _, sc := range scans {
		st := api.CodeScanStatus(sc.Status)
		if st == api.CodeScanStatusPending || st == api.CodeScanStatusRunning {
			anyRunning = true
			break
		}
	}
	// Historical rows lacking frozen required roots never become complete.
	if len(reqRoots) == 0 {
		if !anyRunning && len(scans) > 0 {
			return "settled", false, nil
		}
		return "running", false, nil
	}
	allRootsProven := true
	for _, req := range reqRoots {
		pr, ok := proofByRoot[req.RootID]
		if !ok || !pr.Complete || pr.Withheld {
			allRootsProven = false
			break
		}
		if req.Incarnation != "" && pr.Incarnation != req.Incarnation {
			allRootsProven = false
			break
		}
	}
	if allRootsProven && !anyRunning {
		return "settled", true, nil
	}
	if !anyRunning && (len(scans) > 0 || len(proofs) > 0) {
		var scanners []string
		_ = json.Unmarshal([]byte(scannersJSON), &scanners)
		if len(scanners) == 0 || len(scans) >= len(scanners) || len(proofs) >= len(reqRoots) {
			return "settled", false, nil
		}
	}
	return "running", false, nil
}
