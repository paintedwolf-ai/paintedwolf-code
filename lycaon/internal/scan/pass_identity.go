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

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// ErrCorruptPassRoots is returned when a pass's frozen required_roots_json is
// malformed or contains empty or contradictory root entries.
var ErrCorruptPassRoots = errors.New("corrupt scan pass required roots")

// PassCompletionAudience identifies host-level root completion proofs persisted
// independently of any bound session/workflow recipient.
const PassCompletionAudience = "host:pass_completion"

// RequiredRoot identifies one logical project root frozen into a scan pass at
// start time. Physical filesystem paths are never used as root IDs; CanonicalPath
// and SnapshotID are host-private dispatch/membership bindings omitted from SQL
// pass views. Scanners is set when this root is owed other scanners than the
// pass names.
type RequiredRoot struct {
	RootID        string   `json:"root_id"`
	Incarnation   string   `json:"incarnation"`
	ProjectID     string   `json:"project_id,omitempty"`
	CanonicalPath string   `json:"canonical_path,omitempty"`
	SnapshotID    string   `json:"snapshot_id,omitempty"`
	Scanners      []string `json:"scanners,omitempty"`
}

// PassRecord is the durable host record of one scan pass and its frozen
// required roots.
type PassRecord struct {
	PassID         string
	ProjectID      string
	StartedAt      string
	StartOrder     int64
	Scanners       []string
	RequiredRoots  []RequiredRoot
	HasFrozenRoots bool
	State          string // a ScanPassState value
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
	passProjectID := ""
	for _, r := range roots {
		id := strings.TrimSpace(r.RootID)
		inc := strings.TrimSpace(r.Incarnation)
		proj := strings.TrimSpace(r.ProjectID)
		cp := strings.TrimSpace(r.CanonicalPath)
		snap := strings.TrimSpace(r.SnapshotID)
		if id == "" {
			return nil, fmt.Errorf("%w: empty root_id", ErrCorruptPassRoots)
		}
		if proj != "" {
			if passProjectID != "" && passProjectID != proj {
				return nil, fmt.Errorf("%w: contradictory project_id %q vs %q", ErrCorruptPassRoots, passProjectID, proj)
			}
			passProjectID = proj
		}
		if prev, exists := seen[id]; exists {
			if prev.Incarnation != inc {
				return nil, fmt.Errorf("%w: contradictory incarnations for root %q (%q vs %q)", ErrCorruptPassRoots, id, prev.Incarnation, inc)
			}
			if prev.CanonicalPath != "" && cp != "" && prev.CanonicalPath != cp {
				return nil, fmt.Errorf("%w: contradictory canonical_path for root %q", ErrCorruptPassRoots, id)
			}
			if prev.SnapshotID != "" && snap != "" && prev.SnapshotID != snap {
				return nil, fmt.Errorf("%w: contradictory snapshot_id for root %q", ErrCorruptPassRoots, id)
			}
			if prev.CanonicalPath == "" {
				prev.CanonicalPath = cp
			}
			if prev.SnapshotID == "" {
				prev.SnapshotID = snap
			}
			if prev.ProjectID == "" {
				prev.ProjectID = proj
			}
			if len(prev.Scanners) == 0 {
				prev.Scanners = r.Scanners
			}
			seen[id] = prev
			continue
		}
		seen[id] = RequiredRoot{
			RootID:        id,
			Incarnation:   inc,
			ProjectID:     proj,
			CanonicalPath: cp,
			SnapshotID:    snap,
			Scanners:      r.Scanners,
		}
	}
	out := make([]RequiredRoot, 0, len(seen))
	for _, r := range seen {
		if r.ProjectID == "" {
			r.ProjectID = passProjectID
		}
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
	return s.tx.queries.NextFullPassStartOrder(ctx)
}

// FrozenRootAt returns the root a pass froze for canonicalPath. The pass keeps
// the folder of each root, so a later change of the project cannot change the answer.
func FrozenRootAt(frozen []RequiredRoot, canonicalPath string) (RequiredRoot, bool) {
	i := slices.IndexFunc(frozen, func(r RequiredRoot) bool { return r.CanonicalPath != "" && r.CanonicalPath == canonicalPath })
	if i < 0 {
		return RequiredRoot{}, false
	}
	return frozen[i], true
}

// RequiredRootsEqual reports whether a and b describe the exact same set of
// frozen required roots, incarnations, and project bindings (independent of
// slice order or dispatch-bound snapshot IDs).
func RequiredRootsEqual(a, b []RequiredRoot) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	type key struct{ inc, proj string }
	am := make(map[string]key, len(a))
	for _, r := range a {
		am[r.RootID] = key{inc: r.Incarnation, proj: r.ProjectID}
	}
	for _, r := range b {
		k, ok := am[r.RootID]
		if !ok || k.inc != r.Incarnation || k.proj != r.ProjectID {
			return false
		}
	}
	return true
}

// BindPassRootSnapshot authoritatively binds a secondary root's source snapshot
// into passID's frozen required_roots_json at dispatch time, before any scan
// result is accepted. Foreign canonical paths not frozen into passID and
// attempts to rebind to a different snapshot fail closed.
func (s *FullPassStore) BindPassRootSnapshot(ctx context.Context, passID, canonicalPath, snapshotID string) error {
	passID = strings.TrimSpace(passID)
	canonicalPath = strings.TrimSpace(canonicalPath)
	snapshotID = strings.TrimSpace(snapshotID)
	if s == nil || s.tx.db == nil || passID == "" || canonicalPath == "" || snapshotID == "" {
		return fmt.Errorf("%w: %s", ErrAssessmentIdentityMismatch, passID)
	}
	return s.tx.inTx(ctx, func(qtx *db.Queries, _ *sql.Tx) error {
		raw, err := qtx.GetFullPassRequiredRoots(ctx, passID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: %s", ErrAssessmentIdentityMismatch, passID)
			}
			return err
		}
		var parsed []RequiredRoot
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			return fmt.Errorf("%w: pass %s: %w", ErrCorruptPassRoots, passID, err)
		}
		validated, err := ValidateRequiredRoots(parsed)
		if err != nil {
			return fmt.Errorf("pass %s: %w", passID, err)
		}
		matchedIdx := -1
		for i, r := range validated {
			if r.CanonicalPath == canonicalPath {
				matchedIdx = i
				break
			}
		}
		if matchedIdx < 0 {
			return fmt.Errorf("%w: %s does not include %s", ErrAssessmentIdentityMismatch, passID, canonicalPath)
		}
		if validated[matchedIdx].SnapshotID != "" {
			if validated[matchedIdx].SnapshotID != snapshotID {
				return fmt.Errorf("%w: %s snapshot mismatch for %s", ErrAssessmentIdentityMismatch, passID, canonicalPath)
			}
			return nil
		}
		validated[matchedIdx].SnapshotID = snapshotID
		encoded, err := literaljson.Marshal(validated)
		if err != nil {
			return err
		}
		return qtx.SetFullPassRequiredRoots(ctx, db.SetFullPassRequiredRootsParams{RequiredRootsJson: string(encoded), ID: passID})
	})
}

// RequiredRootsForPass loads and validates the frozen required roots for passID.
func (s *FullPassStore) RequiredRootsForPass(ctx context.Context, passID string) ([]RequiredRoot, bool, error) {
	if s == nil || s.tx.db == nil || strings.TrimSpace(passID) == "" {
		return nil, false, nil
	}
	roots, err := frozenRoots(ctx, s.tx.queries, strings.TrimSpace(passID))
	return roots, len(roots) > 0, err
}

// frozenRoots reads the roots a pass was recorded with, none for an unknown pass.
func frozenRoots(ctx context.Context, queries *db.Queries, passID string) ([]RequiredRoot, error) {
	raw, err := queries.GetFullPassRequiredRoots(ctx, passID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var parsed []RequiredRoot
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, fmt.Errorf("%w: pass %s: %w", ErrCorruptPassRoots, passID, err)
	}
	validated, err := ValidateRequiredRoots(parsed)
	if err != nil {
		return nil, fmt.Errorf("pass %s: %w", passID, err)
	}
	return validated, nil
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
	return s.tx.queries.UpsertPassRootProof(ctx, db.UpsertPassRootProofParams{
		PassID: strings.TrimSpace(proof.PassID), RootID: strings.TrimSpace(proof.RootID), Incarnation: strings.TrimSpace(proof.Incarnation),
		Operation: op, ResultDigest: strings.TrimSpace(proof.ResultDigest), InventoryRevision: strings.TrimSpace(proof.InventoryRevision),
		Audience: strings.TrimSpace(proof.Audience), Complete: flag(proof.Complete), Withheld: flag(proof.Withheld),
		ProofDigest: strings.TrimSpace(proof.ProofDigest), RecordedAt: recordedAt,
	})
}

// ListPassRootProofs returns all durably recorded per-root proofs for passID.
func (s *FullPassStore) ListPassRootProofs(ctx context.Context, passID string) ([]PassRootProof, error) {
	if s == nil || s.tx.db == nil {
		return nil, nil
	}
	rows, err := s.tx.queries.ListPassRootProofs(ctx, strings.TrimSpace(passID))
	if err != nil {
		return nil, err
	}
	out := make([]PassRootProof, 0, len(rows))
	for _, r := range rows {
		out = append(out, PassRootProof{
			PassID: r.PassID, RootID: r.RootID, Incarnation: r.Incarnation, Operation: r.Operation,
			ResultDigest: r.ResultDigest, InventoryRevision: r.InventoryRevision, Audience: r.Audience,
			Complete: r.Complete == 1, Withheld: r.Withheld == 1, ProofDigest: r.ProofDigest, RecordedAt: r.RecordedAt,
		})
	}
	return out, nil
}

// Authoritative SQL pass scope predicate and precedence shared across
// ListPassesForScope, ResolveScanPassForScope, and ListScopedScans.
const (
	passEffectiveTimeSQL = `CASE WHEN p.started_at != '' THEN p.started_at ELSE p.requested_at END`
	// A pass recorded without its roots belongs, like a scan outside every pass,
	// to its folder.
	passScopePredicateSQL = `(EXISTS (
			SELECT 1 FROM json_each(p.required_roots_json) je
			WHERE json_extract(je.value, '$.project_id') = ?
			  AND json_extract(je.value, '$.root_id') = ?
			  AND (? = '' OR json_extract(je.value, '$.incarnation') = ?)
		) OR p.canonical_path = ? AND p.required_roots_json = '[]')`
	// A changed folder is scanned for whoever works in it, outside any pass, so
	// such a scan belongs to the folder and names no pass.
	outsidePassSQL = `NOT EXISTS (
			SELECT 1 FROM scan_run_facts srf
			JOIN security_full_passes p ON p.id = srf.assessment_id
			WHERE srf.scan_id = cs.id
		) AND NOT EXISTS (
			SELECT 1 FROM assessment_scan_bindings asb
			JOIN security_full_passes p ON p.id = asb.assessment_id
			WHERE asb.scan_id = cs.id
		)`
)

func passPrecedenceSQL(effectiveTime, startOrder, passID string) string {
	return effectiveTime + ` DESC, ` + startOrder + ` DESC, ` + passID + ` DESC`
}

var passOrderBySQL = passPrecedenceSQL(passEffectiveTimeSQL, "p.start_order", "p.id")

// ListPassesForProject returns durable scan passes bound explicitly to
// projectID in SQL without decoding unrelated projects, ordered started_at DESC,
// start_order DESC, pass_id DESC.
func (s *FullPassStore) ListPassesForProject(ctx context.Context, projectID string) ([]PassRecord, error) {
	projectID = strings.TrimSpace(projectID)
	if s == nil || s.tx.db == nil || projectID == "" {
		return nil, nil
	}
	return s.queryPassRecords(ctx, `
		SELECT p.id, p.scanners_json, p.requested_at, p.started_at, p.required_roots_json, p.start_order
		FROM security_full_passes p
		WHERE EXISTS (
			SELECT 1 FROM json_each(p.required_roots_json) je
			WHERE json_extract(je.value, '$.project_id') = ?
		)
		ORDER BY `+passOrderBySQL, projectID)
}

// ListPassesForRoot returns durable scan passes whose frozen required_roots
// include rootID in SQL without decoding unrelated roots, ordered started_at DESC,
// start_order DESC, pass_id DESC.
func (s *FullPassStore) ListPassesForRoot(ctx context.Context, rootID string) ([]PassRecord, error) {
	rootID = strings.TrimSpace(rootID)
	if s == nil || s.tx.db == nil || rootID == "" {
		return nil, nil
	}
	return s.queryPassRecords(ctx, `
		SELECT p.id, p.scanners_json, p.requested_at, p.started_at, p.required_roots_json, p.start_order
		FROM security_full_passes p
		WHERE EXISTS (
			SELECT 1 FROM json_each(p.required_roots_json) je
			WHERE json_extract(je.value, '$.root_id') = ?
		)
		ORDER BY `+passOrderBySQL, rootID)
}

// PassIDsWithoutRoots names the passes over a folder that were recorded without
// their roots, so the project they were made for is not known.
func (s *FullPassStore) PassIDsWithoutRoots(ctx context.Context, canonicalPath string) ([]string, error) {
	canonicalPath = strings.TrimSpace(canonicalPath)
	if s == nil || s.tx.db == nil || canonicalPath == "" {
		return nil, nil
	}
	rows, err := s.tx.db.QueryContext(ctx, `
		SELECT id FROM security_full_passes
		WHERE canonical_path = ? AND required_roots_json = '[]' ORDER BY id`, canonicalPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ListPassesForScope returns durable scan passes matching (projectID, rootID,
// incarnation), and the folder's passes without roots, directly in SQL without
// decoding unrelated projects or roots,
// ordered started_at DESC, start_order DESC, pass_id DESC.
func (s *FullPassStore) ListPassesForScope(ctx context.Context, projectID, rootID, incarnation, canonicalPath string) ([]PassRecord, error) {
	projectID = strings.TrimSpace(projectID)
	rootID = strings.TrimSpace(rootID)
	incarnation = strings.TrimSpace(incarnation)
	if s == nil || s.tx.db == nil || projectID == "" || rootID == "" {
		return nil, nil
	}
	return s.queryPassRecords(ctx, `
		SELECT p.id, p.scanners_json, p.requested_at, p.started_at, p.required_roots_json, p.start_order
		FROM security_full_passes p
		WHERE `+passScopePredicateSQL+`
		ORDER BY `+passOrderBySQL, projectID, rootID, incarnation, incarnation, strings.TrimSpace(canonicalPath))
}

// ResolveScanPassForScope performs a single bounded SQL lookup at the durable
// owner driven from the two indexed scan_id sources (scan_run_facts and
// assessment_scan_bindings), deduplicating candidate pass IDs before joining
// security_full_passes by primary key. When multiple authorized passes bind
// scanID, it deterministically returns the newest by started_at DESC,
// start_order DESC, id DESC without scanning unrelated passes or hydrating
// findings. A scan outside every pass resolves to no pass ID; the caller checks
// its folder.
func (s *FullPassStore) ResolveScanPassForScope(ctx context.Context, projectID, rootID, incarnation, canonicalPath, scanID string) (string, bool, error) {
	projectID = strings.TrimSpace(projectID)
	rootID = strings.TrimSpace(rootID)
	incarnation = strings.TrimSpace(incarnation)
	scanID = strings.TrimSpace(scanID)
	if s == nil || s.tx.db == nil || projectID == "" || rootID == "" || scanID == "" {
		return "", false, nil
	}
	var passID string
	err := s.tx.db.QueryRowContext(ctx, `
		WITH candidate_passes(assessment_id) AS MATERIALIZED (
			SELECT assessment_id FROM scan_run_facts WHERE scan_id = ? AND assessment_id != ''
			UNION
			SELECT assessment_id FROM assessment_scan_bindings WHERE scan_id = ? AND assessment_id != ''
		)
		SELECT p.id
		FROM candidate_passes c
		JOIN security_full_passes p ON p.id = c.assessment_id
		WHERE `+passScopePredicateSQL+`
		ORDER BY `+passOrderBySQL+`
		LIMIT 1`,
		scanID, scanID, projectID, rootID, incarnation, incarnation, strings.TrimSpace(canonicalPath),
	).Scan(&passID)
	if errors.Is(err, sql.ErrNoRows) {
		var outside bool
		err = s.tx.db.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM code_scans cs WHERE cs.id = ? AND `+outsidePassSQL+`)`, scanID).Scan(&outside)
		return "", outside, err
	}
	if err != nil {
		return "", false, err
	}
	return passID, true, nil
}

// ListScopedScans lists scans authorized for (projectID, rootID, incarnation,
// canonicalPath) directly in SQL BEFORE applying limit, selecting one
// deterministic pass ID per scan by started_at DESC, start_order DESC, id DESC.
// The folder's scans outside every pass are listed at their creation time with
// no pass ID. Only the returned <= limit rows are hydrated; truncated reports whether more
// authorized scans exist beyond limit.
func (s *FullPassStore) ListScopedScans(ctx context.Context, projectID, rootID, incarnation, canonicalPath string, limit int, hydrateFindings bool) ([]api.CodeScan, bool, error) {
	projectID = strings.TrimSpace(projectID)
	rootID = strings.TrimSpace(rootID)
	incarnation = strings.TrimSpace(incarnation)
	canonicalPath = strings.TrimSpace(canonicalPath)
	if s == nil || s.tx.db == nil || projectID == "" || rootID == "" || canonicalPath == "" {
		return nil, false, nil
	}
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.tx.db.QueryContext(ctx, `
		WITH auth_passes AS (
			SELECT p.id,
			       `+passEffectiveTimeSQL+` AS ord_time,
			       p.start_order
			FROM security_full_passes p
			WHERE `+passScopePredicateSQL+`
		),
		linked AS (
			SELECT srf.scan_id, ap.id AS pass_id, ap.ord_time, ap.start_order
			FROM scan_run_facts srf
			JOIN auth_passes ap ON ap.id = srf.assessment_id
			UNION ALL
			SELECT asb.scan_id, ap.id AS pass_id, ap.ord_time, ap.start_order
			FROM assessment_scan_bindings asb
			JOIN auth_passes ap ON ap.id = asb.assessment_id
		),
		ranked AS (
			SELECT scan_id, pass_id, ord_time, start_order,
			       ROW_NUMBER() OVER (PARTITION BY scan_id ORDER BY `+passPrecedenceSQL("ord_time", "start_order", "pass_id")+`) AS rn
			FROM linked
		)
		SELECT scan_id, pass_id FROM (
			SELECT r.scan_id, r.pass_id, r.ord_time, r.start_order, cs.created_at
			FROM ranked r
			JOIN code_scans cs ON cs.id = r.scan_id
			WHERE r.rn = 1 AND cs.canonical_path = ?
			UNION ALL
			SELECT cs.id, '', cs.created_at, 0, cs.created_at
			FROM code_scans cs
			WHERE cs.canonical_path = ? AND `+outsidePassSQL+`
		)
		ORDER BY `+passPrecedenceSQL("ord_time", "start_order", "pass_id")+`, created_at DESC, scan_id DESC
		LIMIT ?`,
		projectID, rootID, incarnation, incarnation, canonicalPath, canonicalPath, canonicalPath, limit+1,
	)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	type scanRef struct {
		scanID string
		passID string
	}
	var refs []scanRef
	for rows.Next() {
		var ref scanRef
		if err := rows.Scan(&ref.scanID, &ref.passID); err != nil {
			return nil, false, err
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	truncated := len(refs) > limit
	if truncated {
		refs = refs[:limit]
	}
	out := make([]api.CodeScan, 0, len(refs))
	for _, ref := range refs {
		row, gErr := s.tx.queries.GetCodeScan(ctx, ref.scanID)
		if gErr != nil {
			if db.IsNoRows(gErr) {
				continue
			}
			return nil, false, gErr
		}
		scan := codeScanFromRow(row)
		if hydrateFindings && s.reads != nil {
			if _, hErr := s.reads.hydrateScan(ctx, scan); hErr != nil {
				return nil, false, hErr
			}
		} else if hErr := hydrateScanFacts(ctx, s.tx.db, scan); hErr != nil {
			return nil, false, hErr
		}
		scan.AssessmentID = ref.passID
		out = append(out, *scan)
	}
	return out, truncated, nil
}

// ListAllPasses returns every durable scan pass with its frozen required roots.
// Corrupt or contradictory required_roots_json fails closed with ErrCorruptPassRoots.
// Historical rows lacking frozen required roots stay incomplete and never
// synthesize a physical path as a root ID.
func (s *FullPassStore) ListAllPasses(ctx context.Context) ([]PassRecord, error) {
	if s == nil || s.tx.db == nil {
		return nil, nil
	}
	return s.queryPassRecords(ctx, `
		SELECT p.id, p.scanners_json, p.requested_at, p.started_at, p.required_roots_json, p.start_order
		FROM security_full_passes p
		ORDER BY `+passOrderBySQL)
}

func (s *FullPassStore) queryPassRecords(ctx context.Context, query string, args ...any) ([]PassRecord, error) {
	rows, err := s.tx.db.QueryContext(ctx, query, args...)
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
			return nil, fmt.Errorf("%w: pass %s: %w", ErrCorruptPassRoots, r.id, err)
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
		var scanners []string
		if err := json.Unmarshal([]byte(r.scannersJSON), &scanners); err != nil {
			return nil, fmt.Errorf("full pass %s scanners: %w", r.id, err)
		}
		state, complete, err := s.evaluatePassState(ctx, r.id, reqRoots)
		if err != nil {
			return nil, err
		}
		passProjectID := ""
		for _, rr := range reqRoots {
			if rr.ProjectID != "" {
				passProjectID = rr.ProjectID
				break
			}
		}
		out = append(out, PassRecord{
			PassID:         r.id,
			ProjectID:      passProjectID,
			StartedAt:      started,
			StartOrder:     r.startOrder,
			Scanners:       scanners,
			RequiredRoots:  reqRoots,
			HasFrozenRoots: hasFrozen,
			State:          state,
			Complete:       complete,
		})
	}
	return out, nil
}

// evaluatePassState reads a pass's progress and completeness. It settles once
// no scanner owes it a scan and none of its scans is running. It is complete
// when every required root is then proven; passes without frozen roots never are.
func (s *FullPassStore) evaluatePassState(ctx context.Context, passID string, reqRoots []RequiredRoot) (string, bool, error) {
	awaits, err := s.tx.queries.FullPassAwaitsScan(ctx, passID)
	if err != nil {
		return "", false, err
	}
	if awaits != 0 {
		return PassStateRunning, false, nil
	}
	scans, err := s.tx.queries.ListFullPassScans(ctx, passID)
	if err != nil {
		return "", false, err
	}
	if slices.ContainsFunc(scans, func(sc db.CodeScans) bool { return api.CodeScanStatus(sc.Status).IsActive() }) {
		return PassStateRunning, false, nil
	}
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
	unproven := slices.ContainsFunc(reqRoots, func(req RequiredRoot) bool {
		pr, ok := proofByRoot[req.RootID]
		return !ok || !pr.Complete || pr.Withheld || req.Incarnation != "" && pr.Incarnation != req.Incarnation
	})
	return PassStateSettled, len(reqRoots) > 0 && !unproven, nil
}

func flag(set bool) int64 {
	if set {
		return 1
	}
	return 0
}
