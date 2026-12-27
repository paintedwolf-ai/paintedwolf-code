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
// pass views. Scanners is the exact scanner list this root owes the pass.
type RequiredRoot struct {
	RootID            string             `json:"root_id"`
	Incarnation       string             `json:"incarnation"`
	ProjectID         string             `json:"project_id,omitempty"`
	CanonicalPath     string             `json:"canonical_path,omitempty"`
	SnapshotID        string             `json:"snapshot_id,omitempty"`
	Scanners          []string           `json:"scanners"`
	MissingCategories []api.ScanCategory `json:"missing_categories,omitempty"`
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
	ProofsOwed     int64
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
				prev.Scanners = normalizeRootScanners(r.Scanners)
			}
			if len(prev.MissingCategories) == 0 {
				prev.MissingCategories = normalizeScanCategories(r.MissingCategories)
			}
			seen[id] = prev
			continue
		}
		seen[id] = RequiredRoot{
			RootID:            id,
			Incarnation:       inc,
			ProjectID:         proj,
			CanonicalPath:     cp,
			SnapshotID:        snap,
			Scanners:          normalizeRootScanners(r.Scanners),
			MissingCategories: normalizeScanCategories(r.MissingCategories),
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

// RequiredRoot returns the frozen root entry for rootID.
func (p PassRecord) RequiredRoot(rootID string) (RequiredRoot, bool) {
	i := slices.IndexFunc(p.RequiredRoots, func(r RequiredRoot) bool { return r.RootID == rootID })
	if i < 0 {
		return RequiredRoot{}, false
	}
	return p.RequiredRoots[i], true
}

// PassServesRequest reports whether an open pass with openRoots serves a
// request with reqRoots: same roots, every requested scanner per root included
// in the open root's scanners, and the same missing categories per root.
func PassServesRequest(openRoots, reqRoots []RequiredRoot) bool {
	if !RequiredRootsEqual(openRoots, reqRoots) {
		return false
	}
	byID := make(map[string]RequiredRoot, len(openRoots))
	for _, r := range openRoots {
		byID[r.RootID] = r
	}
	for _, req := range reqRoots {
		open := byID[req.RootID]
		if !slices.Equal(normalizeScanCategories(open.MissingCategories), normalizeScanCategories(req.MissingCategories)) {
			return false
		}
		for _, scannerID := range req.WantedScanners() {
			if !slices.Contains(open.WantedScanners(), scannerID) {
				return false
			}
		}
	}
	return true
}

func normalizeRootScanners(in []string) []string {
	out := UniqueSortedStrings(in)
	if out == nil {
		return []string{}
	}
	return out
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
		validated, err := parseRequiredRoots(passID, raw)
		if err != nil {
			return err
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

// parseRequiredRoots decodes and validates a pass's frozen required_roots_json.
func parseRequiredRoots(passID, raw string) ([]RequiredRoot, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var parsed []RequiredRoot
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, fmt.Errorf("%w: pass %s: %w", ErrCorruptPassRoots, passID, err)
	}
	for _, r := range parsed {
		if r.Scanners == nil {
			return nil, fmt.Errorf("%w: pass %s: root %q missing scanners", ErrCorruptPassRoots, passID, r.RootID)
		}
	}
	validated, err := ValidateRequiredRoots(parsed)
	if err != nil {
		return nil, fmt.Errorf("pass %s: %w", passID, err)
	}
	return validated, nil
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
	return parseRequiredRoots(passID, raw)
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

// OwedPassProof names one (pass, folder, audience) proof that has not yet been
// stored for a frozen root whose scans have ended.
type OwedPassProof struct {
	PassID        string
	CanonicalPath string
	Audience      string
}

// OwedPassProofs returns the (pass, folder, audience) proofs still owed in the
// store. An empty passID returns owed proofs across all passes; a non-empty
// passID scopes to that pass.
func (s *FullPassStore) OwedPassProofs(ctx context.Context, passID string) ([]OwedPassProof, error) {
	if s == nil || s.tx.db == nil {
		return nil, nil
	}
	return owedPassProofs(ctx, s.tx.queries, passID)
}

func owedPassProofs(ctx context.Context, q *db.Queries, passID string) ([]OwedPassProof, error) {
	rows, err := q.ListOwedPassProofs(ctx, db.ListOwedPassProofsParams{
		PassID:                strings.TrimSpace(passID),
		HostAudience:          PassCompletionAudience,
		SessionAudienceSuffix: sessionProofAudienceSuffix,
	})
	if err != nil {
		return nil, err
	}
	out := make([]OwedPassProof, 0, len(rows))
	for _, r := range rows {
		out = append(out, OwedPassProof{
			PassID:        r.PassID,
			CanonicalPath: r.CanonicalPath,
			Audience:      r.Audience,
		})
	}
	return out, nil
}

func passRootProofFromRow(r db.ScanPassRootProofs) PassRootProof {
	return PassRootProof{
		PassID: r.PassID, RootID: r.RootID, Incarnation: r.Incarnation, Operation: r.Operation,
		ResultDigest: r.ResultDigest, InventoryRevision: r.InventoryRevision, Audience: r.Audience,
		Complete: r.Complete != 0, Withheld: r.Withheld != 0, ProofDigest: r.ProofDigest, RecordedAt: r.RecordedAt,
	}
}

// ListPassRootProofs returns all durably recorded per-root proofs for passID.
func (s *FullPassStore) ListPassRootProofs(ctx context.Context, passID string) ([]PassRootProof, error) {
	if s == nil || s.tx.db == nil {
		return nil, nil
	}
	return listPassRootProofs(ctx, s.tx.queries, passID)
}

func listPassRootProofs(ctx context.Context, q *db.Queries, passID string) ([]PassRootProof, error) {
	rows, err := q.ListPassRootProofs(ctx, strings.TrimSpace(passID))
	if err != nil {
		return nil, err
	}
	out := make([]PassRootProof, 0, len(rows))
	for _, r := range rows {
		out = append(out, passRootProofFromRow(r))
	}
	return out, nil
}

// PassWithScans is one durable scan pass together with the scans linked to it
// and its missing-member evidence, all read from a single SQLite read snapshot.
type PassWithScans struct {
	Pass         PassRecord
	Scans        []api.CodeScan
	MemberPhases map[FullPassTarget]api.FullPassMemberPhase
	OwedOnPath   map[string]bool
	// FindingsHydrated reports whether Scans carry hydrated findings and
	// MemberPhases rather than summary-only rows.
	FindingsHydrated bool
}

// MemberPhase returns the pass's snapshot phase for (canonicalPath, scannerID).
func (p PassWithScans) MemberPhase(canonicalPath, scannerID string) (api.FullPassMemberPhase, bool) {
	phase, ok := p.MemberPhases[FullPassTarget{CanonicalPath: canonicalPath, ScannerID: scannerID}]
	return phase, ok
}

// OwesOnPath reports whether any scanner still owes this pass a scan on canonicalPath.
func (p PassWithScans) OwesOnPath(canonicalPath string) bool {
	return p.OwedOnPath[canonicalPath]
}

// PassStatusOptions bounds which passes hydrate findings during a project
// pass status read.
type PassStatusOptions struct {
	PassID          string
	HasCurrent      bool
	WantCurrent     bool
	HasLatest       bool
	WantLatest      bool
	HydrateFindings bool
}

func (o PassStatusOptions) wantsPass(i, current int, pass PassRecord) bool {
	if o.PassID != "" && pass.PassID != o.PassID {
		return false
	}
	if o.HasCurrent && (i == current) != o.WantCurrent {
		return false
	}
	if o.HasLatest && (i == 0) != o.WantLatest {
		return false
	}
	return true
}

// ScopedPassOptions bounds which pass details and folder scans a single
// read snapshot hydrates.
type ScopedPassOptions struct {
	// DetailPassID hydrates findings and missing-member phases for this pass
	// ("*" hydrates all passes; empty hydrates none).
	DetailPassID string
	// DetailLatest hydrates findings and missing-member phases for the newest
	// pass in scope.
	DetailLatest bool
	// DetailCurrent hydrates findings and missing-member phases for the newest
	// complete pass in scope.
	DetailCurrent bool
	// IncludeFolderScans also loads the folder's authorized scans (up to limit)
	// from the same snapshot.
	IncludeFolderScans bool
	// HydrateFolderFindings hydrates findings on the returned folder Scans.
	HydrateFolderFindings bool
}

// ScopedPassSnapshot holds one root scope's passes and (optionally) its
// bounded folder scan listing from a single SQLite read snapshot.
type ScopedPassSnapshot struct {
	Passes    []PassWithScans
	Scans     []api.CodeScan
	Truncated bool
}

// ListPassesWithScansForProject returns durable scan passes for projectID from
// a single SQLite read snapshot, hydrating finding details only for passes
// selected by opts.
func (s *FullPassStore) ListPassesWithScansForProject(ctx context.Context, projectID string, opts PassStatusOptions) ([]PassWithScans, error) {
	projectID = strings.TrimSpace(projectID)
	if s == nil || s.tx.db == nil || projectID == "" {
		return nil, nil
	}
	var out []PassWithScans
	err := s.tx.readSnapshot(ctx, func(qtx *db.Queries) error {
		raw, err := qtx.ListFullPassesInOrder(ctx, db.ListFullPassesInOrderParams{ProjectID: projectID})
		if err != nil {
			return err
		}
		summaries, err := s.readPassSummaries(ctx, qtx, raw, "")
		if err != nil {
			return err
		}
		current := slices.IndexFunc(summaries, func(item passSummary) bool {
			return item.rec.ProjectID == projectID && len(item.rec.RequiredRoots) > 0 && item.rec.Complete
		})
		out = make([]PassWithScans, 0, len(summaries))
		for i, sum := range summaries {
			hydrate := opts.HydrateFindings && opts.wantsPass(i, current, sum.rec) && s.reads != nil
			scans, err := hydratePassScanRows(ctx, qtx, sum.rec.PassID, sum.scanRows, hydrate)
			if err != nil {
				return err
			}
			out = append(out, PassWithScans{
				Pass:             sum.rec,
				Scans:            scans,
				OwedOnPath:       sum.owedOnPath,
				FindingsHydrated: hydrate,
			})
		}
		return nil
	})
	return out, err
}

// PassIDsWithoutRoots names the passes over a folder that were recorded without
// their roots, so the project they were made for is not known.
func (s *FullPassStore) PassIDsWithoutRoots(ctx context.Context, canonicalPath string) ([]string, error) {
	canonicalPath = strings.TrimSpace(canonicalPath)
	if s == nil || s.tx.db == nil || canonicalPath == "" {
		return nil, nil
	}
	return s.tx.queries.ListFullPassIDsWithoutRoots(ctx, canonicalPath)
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
	return s.passRecords(ctx, db.ListFullPassesInOrderParams{
		ProjectID: projectID, RootID: rootID, Incarnation: incarnation, CanonicalPath: strings.TrimSpace(canonicalPath),
	})
}

// ListScopedSnapshot returns one root scope's passes and (optionally) its
// bounded folder scan listing from a single SQLite read snapshot, hydrating
// finding details and missing-member phases only for the passes selected by opts.
func (s *FullPassStore) ListScopedSnapshot(ctx context.Context, projectID, rootID, incarnation, canonicalPath string, limit int, opts ScopedPassOptions) (ScopedPassSnapshot, error) {
	projectID = strings.TrimSpace(projectID)
	rootID = strings.TrimSpace(rootID)
	incarnation = strings.TrimSpace(incarnation)
	canonicalPath = strings.TrimSpace(canonicalPath)
	if s == nil || s.tx.db == nil || projectID == "" || rootID == "" {
		return ScopedPassSnapshot{}, nil
	}
	if limit <= 0 {
		limit = 500
	}
	var snap ScopedPassSnapshot
	err := s.tx.readSnapshot(ctx, func(qtx *db.Queries) error {
		raw, err := qtx.ListFullPassesInOrder(ctx, db.ListFullPassesInOrderParams{
			ProjectID: projectID, RootID: rootID, Incarnation: incarnation, CanonicalPath: canonicalPath,
		})
		if err != nil {
			return err
		}
		summaries, err := s.readPassSummaries(ctx, qtx, raw, canonicalPath)
		if err != nil {
			return err
		}
		current := slices.IndexFunc(summaries, func(item passSummary) bool { return item.rec.Complete })
		roots := make(map[string]fullPassRoot)
		snap.Passes = make([]PassWithScans, 0, len(summaries))
		for i, sum := range summaries {
			wantDetails := opts.DetailPassID == "*" ||
				(opts.DetailPassID != "" && sum.rec.PassID == opts.DetailPassID) ||
				(opts.DetailLatest && i == 0) ||
				(opts.DetailCurrent && i == current)
			hydrate := wantDetails && s.reads != nil
			scans, err := hydratePassScanRows(ctx, qtx, sum.rec.PassID, sum.scanRows, hydrate)
			if err != nil {
				return err
			}
			var phases map[FullPassTarget]api.FullPassMemberPhase
			if wantDetails {
				phases, err = memberPhasesWith(ctx, qtx, s.series, sum.rec.PassID, sum.canonicalPath, sum.rec.Scanners, sum.rec.RequiredRoots, sum.obligations, scans, roots)
				if err != nil {
					return err
				}
			}
			snap.Passes = append(snap.Passes, PassWithScans{
				Pass:             sum.rec,
				Scans:            scans,
				MemberPhases:     phases,
				OwedOnPath:       sum.owedOnPath,
				FindingsHydrated: wantDetails,
			})
		}
		if !opts.IncludeFolderScans || canonicalPath == "" {
			return nil
		}
		encoded, err := encodePassOrder(raw)
		if err != nil {
			return err
		}
		refs, err := qtx.ListScansWithPass(ctx, db.ListScansWithPassParams{
			CanonicalPath: canonicalPath, PassesJson: encoded, MaxScans: int64(limit) + 1,
		})
		if err != nil {
			return err
		}
		snap.Truncated = len(refs) > limit
		if snap.Truncated {
			refs = refs[:limit]
		}
		snap.Scans = make([]api.CodeScan, 0, len(refs))
		for _, ref := range refs {
			row, gErr := qtx.GetCodeScan(ctx, ref.ID)
			if gErr != nil {
				if db.IsNoRows(gErr) {
					continue
				}
				return gErr
			}
			scan := codeScanFromRow(row)
			if _, hErr := hydrateStoredScan(ctx, qtx, scan, opts.HydrateFolderFindings); hErr != nil {
				return hErr
			}
			scan.AssessmentID = ref.PassID
			snap.Scans = append(snap.Scans, *scan)
		}
		return nil
	})
	return snap, err
}

// ListScopedScans lists scans authorized for (projectID, rootID, incarnation,
// canonicalPath) directly in SQL BEFORE applying limit, each with the newest
// pass of the scope that holds it.
func (s *FullPassStore) ListScopedScans(ctx context.Context, projectID, rootID, incarnation, canonicalPath string, limit int, hydrateFindings bool) ([]api.CodeScan, bool, error) {
	if strings.TrimSpace(canonicalPath) == "" {
		return nil, false, nil
	}
	snap, err := s.ListScopedSnapshot(ctx, projectID, rootID, incarnation, canonicalPath, limit, ScopedPassOptions{
		IncludeFolderScans:    true,
		HydrateFolderFindings: hydrateFindings,
	})
	return snap.Scans, snap.Truncated, err
}

// encodePassOrder hands ListScansWithPass the passes in their order.
func encodePassOrder(passes []db.ListFullPassesInOrderRow) (string, error) {
	type orderedPass struct {
		ID string `json:"id"`
		At string `json:"at"`
	}
	ordered := make([]orderedPass, 0, len(passes))
	for _, pass := range passes {
		ordered = append(ordered, orderedPass{ID: pass.ID, At: pass.EffectiveAt})
	}
	encoded, err := literaljson.Marshal(ordered)
	return string(encoded), err
}

// ResolveScanPassForScope names the newest pass of the scope that holds scanID.
// It reads that scan and its passes through their indexes, never other passes,
// and no findings. A scan outside every pass resolves to no pass ID; the caller
// checks its folder.
func (s *FullPassStore) ResolveScanPassForScope(ctx context.Context, projectID, rootID, incarnation, canonicalPath, scanID string) (string, bool, error) {
	projectID = strings.TrimSpace(projectID)
	rootID = strings.TrimSpace(rootID)
	incarnation = strings.TrimSpace(incarnation)
	scanID = strings.TrimSpace(scanID)
	if s == nil || s.tx.db == nil || projectID == "" || rootID == "" || scanID == "" {
		return "", false, nil
	}
	canonicalPath = strings.TrimSpace(canonicalPath)
	passID, visible := "", false
	err := s.tx.readSnapshot(ctx, func(queries *db.Queries) error {
		passes, err := queries.ListFullPassesInOrder(ctx, db.ListFullPassesInOrderParams{
			ProjectID: projectID, RootID: rootID, Incarnation: incarnation, CanonicalPath: canonicalPath, ScanID: scanID,
		})
		if err != nil {
			return err
		}
		if len(passes) > 0 {
			passID, visible = passes[0].ID, true
			return nil
		}
		outside, err := queries.ListScansWithPass(ctx, db.ListScansWithPassParams{
			CanonicalPath: canonicalPath, ScanID: scanID, PassesJson: "[]", MaxScans: 1,
		})
		visible = len(outside) > 0
		return err
	})
	return passID, visible && err == nil, err
}

// PassWithScans reads one durable scan pass together with its hydrated scans,
// missing-member phases, and per-path obligations from a single SQLite read
// snapshot. Returns (nil, nil) when unknown.
func (s *FullPassStore) PassWithScans(ctx context.Context, passID string) (*PassWithScans, error) {
	passID = strings.TrimSpace(passID)
	if s == nil || s.tx.db == nil || passID == "" {
		return nil, nil
	}
	var result *PassWithScans
	err := s.tx.readSnapshot(ctx, func(qtx *db.Queries) error {
		row, err := qtx.GetFullPass(ctx, passID)
		if db.IsNoRows(err) {
			return nil
		}
		if err != nil {
			return err
		}
		effectiveAt := row.RequestedAt
		if row.StartedAt != "" {
			effectiveAt = row.StartedAt
		}
		sum, err := s.readPassSummary(ctx, qtx, row.ID, row.CanonicalPath, row.ScannersJson, row.RequiredRootsJson, effectiveAt, row.StartOrder)
		if err != nil {
			return err
		}
		hydrate := s.reads != nil
		scans, err := hydratePassScanRows(ctx, qtx, sum.rec.PassID, sum.scanRows, hydrate)
		if err != nil {
			return err
		}
		phases, err := memberPhasesWith(ctx, qtx, s.series, sum.rec.PassID, sum.canonicalPath, sum.rec.Scanners, sum.rec.RequiredRoots, sum.obligations, scans, nil)
		if err != nil {
			return err
		}
		item := PassWithScans{
			Pass:             sum.rec,
			Scans:            scans,
			MemberPhases:     phases,
			OwedOnPath:       sum.owedOnPath,
			FindingsHydrated: hydrate,
		}
		result = &item
		return nil
	})
	return result, err
}

type passSummary struct {
	rec           PassRecord
	canonicalPath string
	obligations   []FullPassMemberObligation
	owedOnPath    map[string]bool
	scanRows      []db.CodeScans
}

func (s *FullPassStore) readPassSummaries(ctx context.Context, qtx *db.Queries, raw []db.ListFullPassesInOrderRow, fallbackCanonicalPath string) ([]passSummary, error) {
	out := make([]passSummary, 0, len(raw))
	for _, r := range raw {
		sum, err := s.readPassSummary(ctx, qtx, r.ID, fallbackCanonicalPath, r.ScannersJson, r.RequiredRootsJson, r.EffectiveAt, r.StartOrder)
		if err != nil {
			return nil, err
		}
		out = append(out, sum)
	}
	return out, nil
}

func (s *FullPassStore) readPassSummary(ctx context.Context, q *db.Queries, id, canonicalPath, scannersJSON, requiredRootsJSON, effectiveAt string, startOrder int64) (passSummary, error) {
	reqRoots, err := parseRequiredRoots(id, requiredRootsJSON)
	if err != nil {
		return passSummary{}, err
	}
	hasFrozen := len(reqRoots) > 0
	var scanners []string
	if err := json.Unmarshal([]byte(scannersJSON), &scanners); err != nil {
		return passSummary{}, fmt.Errorf("full pass %s scanners: %w", id, err)
	}
	// Read obligations before scans inside the caller's snapshot so a concurrent
	// scan bind cannot split running state across reads.
	obligations, err := s.memberObligationsWith(ctx, q, id, "", "")
	if err != nil {
		return passSummary{}, err
	}
	owedOnPath := make(map[string]bool)
	anyOwed := false
	for _, ob := range obligations {
		if ob.State == FullPassObligationNotStarted || ob.State == FullPassObligationPutBack {
			owedOnPath[ob.CanonicalPath] = true
			anyOwed = true
		}
	}
	scanRows, err := q.ListFullPassScans(ctx, id)
	if err != nil {
		return passSummary{}, err
	}
	state, complete, proofsOwed, err := evaluatePassStateFromRows(ctx, q, id, reqRoots, anyOwed, scanRows)
	if err != nil {
		return passSummary{}, err
	}
	passProjectID := ""
	for _, rr := range reqRoots {
		if rr.ProjectID != "" {
			passProjectID = rr.ProjectID
			break
		}
	}
	return passSummary{
		rec: PassRecord{
			PassID:         id,
			ProjectID:      passProjectID,
			StartedAt:      effectiveAt,
			StartOrder:     startOrder,
			Scanners:       scanners,
			RequiredRoots:  reqRoots,
			HasFrozenRoots: hasFrozen,
			State:          state,
			Complete:       complete,
			ProofsOwed:     proofsOwed,
		},
		canonicalPath: canonicalPath,
		obligations:   obligations,
		owedOnPath:    owedOnPath,
		scanRows:      scanRows,
	}, nil
}

func evaluatePassStateFromRows(ctx context.Context, q *db.Queries, passID string, reqRoots []RequiredRoot, anyOwed bool, scans []db.CodeScans) (string, bool, int64, error) {
	if anyOwed {
		return PassStateRunning, false, 0, nil
	}
	if slices.ContainsFunc(scans, func(sc db.CodeScans) bool { return api.CodeScanStatus(sc.Status).IsActive() }) {
		return PassStateRunning, false, 0, nil
	}
	proofs, err := listPassRootProofs(ctx, q, passID)
	if err != nil {
		return "", false, 0, err
	}
	owed, err := owedPassProofs(ctx, q, passID)
	if err != nil {
		return "", false, 0, err
	}
	proofsOwed := int64(len(owed))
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
	return PassStateSettled, len(reqRoots) > 0 && !unproven && proofsOwed == 0, proofsOwed, nil
}

// PassRecord reads one durable scan pass with its frozen required roots by ID.
// Returns (nil, nil) when unknown, and fails closed with ErrCorruptPassRoots
// if the pass's own required_roots_json is corrupt.
func (s *FullPassStore) PassRecord(ctx context.Context, passID string) (*PassRecord, error) {
	passID = strings.TrimSpace(passID)
	if s == nil || s.tx.db == nil || passID == "" {
		return nil, nil
	}
	var result *PassRecord
	err := s.tx.readSnapshot(ctx, func(qtx *db.Queries) error {
		row, err := qtx.GetFullPass(ctx, passID)
		if db.IsNoRows(err) {
			return nil
		}
		if err != nil {
			return err
		}
		effectiveAt := row.RequestedAt
		if row.StartedAt != "" {
			effectiveAt = row.StartedAt
		}
		sum, err := s.readPassSummary(ctx, qtx, row.ID, row.CanonicalPath, row.ScannersJson, row.RequiredRootsJson, effectiveAt, row.StartOrder)
		if err != nil {
			return err
		}
		rec := sum.rec
		result = &rec
		return nil
	})
	return result, err
}

// ListAllPasses returns every durable scan pass with its frozen required roots.
// Corrupt or contradictory required_roots_json fails closed with ErrCorruptPassRoots.
// Historical rows lacking frozen required roots stay incomplete and never
// synthesize a physical path as a root ID.
func (s *FullPassStore) ListAllPasses(ctx context.Context) ([]PassRecord, error) {
	if s == nil || s.tx.db == nil {
		return nil, nil
	}
	return s.passRecords(ctx, db.ListFullPassesInOrderParams{})
}

func (s *FullPassStore) passRecords(ctx context.Context, scope db.ListFullPassesInOrderParams) ([]PassRecord, error) {
	var out []PassRecord
	err := s.tx.readSnapshot(ctx, func(qtx *db.Queries) error {
		raw, err := qtx.ListFullPassesInOrder(ctx, scope)
		if err != nil {
			return err
		}
		summaries, err := s.readPassSummaries(ctx, qtx, raw, scope.CanonicalPath)
		if err != nil {
			return err
		}
		out = make([]PassRecord, 0, len(summaries))
		for _, sum := range summaries {
			out = append(out, sum.rec)
		}
		return nil
	})
	return out, err
}

func flag(set bool) int64 {
	if set {
		return 1
	}
	return 0
}
