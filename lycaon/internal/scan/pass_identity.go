package scan

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// RequiredRoot identifies one root frozen into a scan pass at start time.
// Detaching or hiding a root never removes it from a pass's required roots.
type RequiredRoot struct {
	RootID      string `json:"root_id"`
	Incarnation string `json:"incarnation"`
}

// PassRecord is the durable host record of one scan pass and its frozen
// required roots.
type PassRecord struct {
	PassID        string
	StartedAt     string
	StartOrder    int64
	RequiredRoots []RequiredRoot
	State         string // running | settled
	Complete      bool
}

// PassRootProof records one root's durable proof completion state for a pass.
type PassRootProof struct {
	PassID      string
	RootID      string
	Incarnation string
	Complete    bool
	Withheld    bool
	ProofDigest string
	RecordedAt  string
}

func normalizeRequiredRoots(roots []RequiredRoot, fallbackPath string) []RequiredRoot {
	seen := map[string]RequiredRoot{}
	for _, r := range roots {
		id := strings.TrimSpace(r.RootID)
		if id == "" {
			continue
		}
		seen[id] = RequiredRoot{RootID: id, Incarnation: strings.TrimSpace(r.Incarnation)}
	}
	if len(seen) == 0 && strings.TrimSpace(fallbackPath) != "" {
		id := strings.TrimSpace(fallbackPath)
		seen[id] = RequiredRoot{RootID: id}
	}
	out := make([]RequiredRoot, 0, len(seen))
	for _, r := range seen {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b RequiredRoot) int { return cmp.Compare(a.RootID, b.RootID) })
	return out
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
	complete := 0
	if proof.Complete {
		complete = 1
	}
	withheld := 0
	if proof.Withheld {
		withheld = 1
	}
	_, err := s.tx.db.ExecContext(ctx, `
		INSERT INTO scan_pass_root_proofs (pass_id, root_id, incarnation, complete, withheld, proof_digest, recorded_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (pass_id, root_id) DO UPDATE SET
			incarnation = excluded.incarnation,
			complete = excluded.complete,
			withheld = excluded.withheld,
			proof_digest = excluded.proof_digest,
			recorded_at = excluded.recorded_at`,
		strings.TrimSpace(proof.PassID), strings.TrimSpace(proof.RootID), strings.TrimSpace(proof.Incarnation),
		complete, withheld, strings.TrimSpace(proof.ProofDigest), recordedAt)
	return err
}

// ListPassRootProofs returns all durably recorded per-root proofs for passID.
func (s *FullPassStore) ListPassRootProofs(ctx context.Context, passID string) ([]PassRootProof, error) {
	if s == nil || s.tx.db == nil {
		return nil, nil
	}
	rows, err := s.tx.db.QueryContext(ctx, `
		SELECT pass_id, root_id, incarnation, complete, withheld, proof_digest, recorded_at
		FROM scan_pass_root_proofs
		WHERE pass_id = ?
		ORDER BY root_id`, strings.TrimSpace(passID))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []PassRootProof
	for rows.Next() {
		var p PassRootProof
		var comp, wh int
		if err := rows.Scan(&p.PassID, &p.RootID, &p.Incarnation, &comp, &wh, &p.ProofDigest, &p.RecordedAt); err != nil {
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

// ListAllPasses returns every durable scan pass with its frozen required roots,
// never inferring required roots or completion from current root visibility.
func (s *FullPassStore) ListAllPasses(ctx context.Context) ([]PassRecord, error) {
	if s == nil || s.tx.db == nil {
		return nil, nil
	}
	rows, err := s.tx.db.QueryContext(ctx, `
		SELECT id, canonical_path, scanners_json, requested_at, started_at, required_roots_json, start_order
		FROM security_full_passes
		ORDER BY CASE WHEN started_at != '' THEN started_at ELSE requested_at END DESC, start_order DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type rawPass struct {
		id           string
		canonical    string
		scannersJSON string
		requestedAt  string
		startedAt    string
		rootsJSON    string
		startOrder   int64
	}
	var raw []rawPass
	for rows.Next() {
		var r rawPass
		if err := rows.Scan(&r.id, &r.canonical, &r.scannersJSON, &r.requestedAt, &r.startedAt, &r.rootsJSON, &r.startOrder); err != nil {
			return nil, err
		}
		raw = append(raw, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]PassRecord, 0, len(raw))
	for _, r := range raw {
		var reqRoots []RequiredRoot
		_ = json.Unmarshal([]byte(r.rootsJSON), &reqRoots)
		reqRoots = normalizeRequiredRoots(reqRoots, r.canonical)
		started := r.startedAt
		if started == "" {
			started = r.requestedAt
		}
		state, complete, err := s.evaluatePassState(ctx, r.id, r.scannersJSON, reqRoots)
		if err != nil {
			return nil, err
		}
		out = append(out, PassRecord{
			PassID:        r.id,
			StartedAt:     started,
			StartOrder:    r.startOrder,
			RequiredRoots: reqRoots,
			State:         state,
			Complete:      complete,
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
		proofByRoot[pr.RootID] = pr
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
	if len(reqRoots) == 0 {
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
	// If there are recorded proofs (some failed/incomplete) or all scans are terminal, state is settled (incomplete).
	if !anyRunning && (len(scans) > 0 || len(proofs) > 0) {
		var scanners []string
		_ = json.Unmarshal([]byte(scannersJSON), &scanners)
		if len(scanners) == 0 || len(scans) >= len(scanners) || len(proofs) >= len(reqRoots) {
			return "settled", false, nil
		}
	}
	return "running", false, nil
}
