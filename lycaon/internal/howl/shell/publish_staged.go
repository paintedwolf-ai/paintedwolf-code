package shell

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"modernc.org/sqlite"
)

// OverlayOutboxPrefix identifies file-overlay outbox entries stored in
// howl_outbox atomically with a staged database commit.
const OverlayOutboxPrefix = "overlay:"

// OverlayOutboxEntry is a durable outbox record written in the same SQLite
// transaction as the database commit so step 6 can publish (and retry across
// restarts) the file overlay.
type OverlayOutboxEntry struct {
	ID      string
	Payload []byte
}

// StagedChangeSummary is the computed change set of one staged root against
// its committed base, used for preflight, approval review, and receipts.
type StagedChangeSummary struct {
	RootID         string
	BaseGeneration int64
	Created        []string
	Changed        []string
	Dropped        []string
	PriorRows      map[string]int64
	ResultingRows  map[string]int64
	Destructive    bool
	Sequences      map[string]int64
	Recreated      map[string]bool
	Digest         string
	Review         StagedReviewRecord
}

// AllObjects returns the sorted deduplicated list of all affected object names.
func (s StagedChangeSummary) AllObjects() []string {
	seen := map[string]bool{}
	for _, list := range [][]string{s.Created, s.Changed, s.Dropped} {
		for _, name := range list {
			seen[name] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// PublishStagedRequest configures publication of one staged root through the
// existing import path.
type PublishStagedRequest struct {
	Invocation            Invocation
	Stage                 Staging
	OverlayOutbox         *OverlayOutboxEntry
	FileEffects           []StagedFileEffect
	InvocationBases       map[string]int64
	InvocationRootDigests map[string]string
	Screen                func(string) (string, int)
	ScreenKey             []byte
	Preflight             func(ctx context.Context, summary StagedChangeSummary) error
	BeforeStep            func(ctx context.Context, step string) error
}

// PreparedStagedPublish is the verified, approved plan produced by
// PreflightStaged before any destination database is mutated.
type PreparedStagedPublish struct {
	Summary           StagedChangeSummary
	Write             Write
	Empty             bool
	releaseOnce       sync.Once
	reviewRelease     func()
	checkpointRelease func()
}

// Release discharges any retained review and destructive checkpoint
// reservations held by p. It is idempotent and safe to call on a nil receiver.
func (p *PreparedStagedPublish) Release() {
	if p == nil {
		return
	}
	p.releaseOnce.Do(func() {
		if p.checkpointRelease != nil {
			p.checkpointRelease()
			p.checkpointRelease = nil
		}
		if p.reviewRelease != nil {
			p.reviewRelease()
			p.reviewRelease = nil
		}
	})
}

// InspectStagedSummary computes the verified root identity, base generation,
// and normalized root digest for one staged root without mutating or approving
// it, so multi-root settlement can bind the complete invocation before review.
func InspectStagedSummary(ctx context.Context, req PublishStagedRequest) (StagedChangeSummary, bool, error) {
	if req.Stage == nil {
		return StagedChangeSummary{}, false, fail(Admission, "missing staged namespace")
	}
	changes, err := req.Stage.Changes()
	if err != nil {
		return StagedChangeSummary{}, false, err
	}
	if changes.Empty() {
		return StagedChangeSummary{}, true, nil
	}
	var summary StagedChangeSummary
	var empty bool
	_, err = runTransfer(ctx, req.Invocation, func(ctx context.Context, s *session) error {
		if err := s.checkDelivery(ctx); err != nil {
			return err
		}
		stagedDB, stagedConn, err := openStagedReadOnly(ctx, req.Stage.Path())
		if err != nil {
			return err
		}
		defer func() { _ = errors.Join(stagedConn.Close(), stagedDB.Close()) }()
		pub := &stagedPublisher{s: s, changes: changes}
		if err := pub.verifyBase(ctx, nil); err != nil {
			return err
		}
		in, err := inspectStaged(ctx, s.store.c, stagedConn, s.store.policy, changes)
		if err != nil {
			return err
		}
		summary, err = buildChangeSummary(ctx, s.store.leases["main"].RootID, s.store.generations["main"], in, changes)
		if err != nil {
			return err
		}
		reviewRelease, err := buildStagedReviewAndDigest(ctx, in, &summary, req, s.store.in.Budget)
		if err != nil {
			return err
		}
		defer reviewRelease()
		if len(summary.Created) == 0 && len(summary.Changed) == 0 && len(summary.Dropped) == 0 && !changes.SequenceChanged {
			empty = true
		}
		return nil
	})
	return summary, empty, err
}

// PreflightStaged computes, preflights, and obtains required write approvals
// for one staged root without mutating the destination database.
func PreflightStaged(ctx context.Context, req PublishStagedRequest) (*PreparedStagedPublish, error) {
	if req.Stage == nil {
		return nil, fail(Admission, "missing staged namespace")
	}
	if req.OverlayOutbox != nil && !strings.HasPrefix(req.OverlayOutbox.ID, OverlayOutboxPrefix) {
		return nil, fail(Admission, "invalid overlay outbox identity")
	}
	changes, err := req.Stage.Changes()
	if err != nil {
		return nil, err
	}
	if changes.Empty() {
		return &PreparedStagedPublish{Empty: true}, nil
	}
	var prepared PreparedStagedPublish
	_, err = runTransfer(ctx, req.Invocation, func(ctx context.Context, s *session) error {
		if err := callStepHook(ctx, req.BeforeStep, "revalidate"); err != nil {
			return err
		}
		if err := s.checkDelivery(ctx); err != nil {
			return err
		}
		stagedDB, stagedConn, err := openStagedReadOnly(ctx, req.Stage.Path())
		if err != nil {
			return err
		}
		defer func() { _ = errors.Join(stagedConn.Close(), stagedDB.Close()) }()

		if err := callStepHook(ctx, req.BeforeStep, "compute"); err != nil {
			return err
		}
		pub := &stagedPublisher{s: s, changes: changes}
		if err := pub.verifyBase(ctx, nil); err != nil {
			return err
		}
		in, err := inspectStaged(ctx, s.store.c, stagedConn, s.store.policy, changes)
		if err != nil {
			return err
		}
		summary, err := buildChangeSummary(ctx, s.store.leases["main"].RootID, s.store.generations["main"], in, changes)
		if err != nil {
			return err
		}
		reviewRelease, err := buildStagedReviewAndDigest(ctx, in, &summary, req, s.store.in.Budget)
		if err != nil {
			return err
		}
		prepared.reviewRelease = reviewRelease
		prepared.Summary = summary

		if err := callStepHook(ctx, req.BeforeStep, "preflight"); err != nil {
			return err
		}
		if err := in.checkShapes(ctx); err != nil {
			return err
		}
		if len(summary.Created) == 0 && len(summary.Changed) == 0 && len(summary.Dropped) == 0 && !changes.SequenceChanged {
			prepared.Empty = true
			return nil
		}
		if req.Preflight != nil {
			if err := req.Preflight(ctx, summary); err != nil {
				return err
			}
		}

		if summary.Destructive {
			release, err := reserveDestructiveCheckpoint(ctx, s, &summary)
			if err != nil {
				prepared.Summary = summary
				return err
			}
			prepared.checkpointRelease = release
			prepared.Summary = summary
		}

		if err := callStepHook(ctx, req.BeforeStep, "approve"); err != nil {
			return err
		}
		w := buildStagedWrite(summary)
		if s.store.in.AdmitWrite == nil {
			if summary.Destructive {
				summary.Review.Decision = ReviewDecisionRequired
				prepared.Summary = summary
				return fail(Admission, "missing analytical write admission")
			}
			summary.Review.Decision = ReviewDecisionUnnecessary
			prepared.Summary = summary
			prepared.Write = w
			return nil
		}
		if err := s.approve(ctx, w); err != nil {
			if errors.Is(err, ErrReviewPending) {
				summary.Review.Decision = ReviewDecisionPending
			} else {
				summary.Review.Decision = ReviewDecisionDenied
			}
			prepared.Summary = summary
			return err
		}
		if summary.Destructive {
			summary.Review.Decision = ReviewDecisionGranted
		} else {
			summary.Review.Decision = ReviewDecisionUnnecessary
		}
		prepared.Summary = summary
		prepared.Write = w
		return nil
	})
	if err != nil {
		prepared.Release()
		return &prepared, err
	}
	if prepared.Empty {
		prepared.Release()
	}
	return &prepared, nil
}

// CommitStaged re-checks destination base generation/schema and imports a
// preflighted staged root into its committed destination database in one
// transaction.
func CommitStaged(ctx context.Context, req PublishStagedRequest, prepared *PreparedStagedPublish) (Result, StagedChangeSummary, error) {
	if prepared == nil {
		return Result{Status: 1}, StagedChangeSummary{}, fail(Admission, "missing prepared staged publish")
	}
	defer prepared.Release()
	if prepared.Empty {
		return Result{}, prepared.Summary, nil
	}
	if req.Stage == nil {
		return Result{Status: 1}, prepared.Summary, fail(Admission, "missing staged namespace")
	}
	if req.OverlayOutbox != nil && !strings.HasPrefix(req.OverlayOutbox.ID, OverlayOutboxPrefix) {
		return Result{Status: 1}, prepared.Summary, fail(Admission, "invalid overlay outbox identity")
	}
	changes, err := req.Stage.Changes()
	if err != nil {
		return Result{Status: 1}, prepared.Summary, err
	}
	summary := prepared.Summary
	res, err := runTransfer(ctx, req.Invocation, func(ctx context.Context, s *session) error {
		if err := s.checkDelivery(ctx); err != nil {
			return err
		}
		stagedDB, stagedConn, err := openStagedReadOnly(ctx, req.Stage.Path())
		if err != nil {
			return err
		}
		defer func() { _ = errors.Join(stagedConn.Close(), stagedDB.Close()) }()

		pub := &stagedPublisher{s: s, changes: changes, summary: summary}
		if s.store.leases["main"].RootID != summary.RootID {
			return &ConflictError{
				Reason:             "root_replaced",
				Objects:            summary.AllObjects(),
				ExpectedGeneration: summary.BaseGeneration,
				CurrentGeneration:  s.store.generations["main"],
			}
		}
		if err := pub.verifyBase(ctx, summary.AllObjects()); err != nil {
			return err
		}
		in, err := inspectStaged(ctx, s.store.c, stagedConn, s.store.policy, changes)
		if err != nil {
			return err
		}
		rebuilt, err := buildChangeSummary(ctx, s.store.leases["main"].RootID, s.store.generations["main"], in, changes)
		if err != nil {
			return err
		}
		rebuiltRelease, err := buildStagedReviewAndDigest(ctx, in, &rebuilt, req, s.store.in.Budget)
		if err != nil {
			return err
		}
		defer rebuiltRelease()
		if rebuilt.Digest != summary.Digest {
			return fail(ReviewDenied, "staged change set changed after approval")
		}
		pub.in = in
		if err := callStepHook(ctx, req.BeforeStep, "import"); err != nil {
			return err
		}
		return pub.importStaged(ctx, prepared.Write, req.OverlayOutbox, req.BeforeStep)
	})
	return res, summary, err
}

// stagedPublisher owns the import phase for one staged root against its
// committed destination connection.
type stagedPublisher struct {
	s       *session
	in      *stagedInspect
	changes StagedChanges
	summary StagedChangeSummary
}

func callStepHook(ctx context.Context, hook func(context.Context, string) error, step string) error {
	if hook == nil {
		return nil
	}
	return hook(ctx, step)
}

func openStagedReadOnly(ctx context.Context, path string) (*sql.DB, *sql.Conn, error) {
	uri, err := privatePath(path, true, false)
	if err != nil {
		return nil, nil, err
	}
	d := sqlite.NewPrivateDriver()
	db, c, err := sqlconn.Open(ctx, d, uri)
	if err != nil {
		d.ReleasePrivateModules()
		return nil, nil, err
	}
	if err := sqlconn.Limits(c); err != nil {
		_ = errors.Join(c.Close(), db.Close())
		d.ReleasePrivateModules()
		return nil, nil, err
	}
	if _, err := c.ExecContext(ctx, "PRAGMA trusted_schema=OFF; PRAGMA temp_store=MEMORY; PRAGMA foreign_keys=ON"); err != nil {
		_ = errors.Join(c.Close(), db.Close())
		d.ReleasePrivateModules()
		return nil, nil, err
	}
	return db, c, nil
}

func (p *stagedPublisher) verifyBase(ctx context.Context, objects []string) error {
	expectedGen := p.changes.Generation
	if expectedGen < 0 {
		expectedGen = 0
	}
	if p.s.store.generations["main"] != expectedGen {
		return &ConflictError{
			Reason:             "stale_generation",
			Objects:            objects,
			ExpectedGeneration: expectedGen,
			CurrentGeneration:  p.s.store.generations["main"],
		}
	}
	if p.changes.Generation >= 0 {
		currentSchema, err := p.s.store.agentSchema(ctx)
		if err != nil {
			return err
		}
		if currentSchema != p.changes.BaseSchema {
			return &ConflictError{
				Reason:             "schema_changed",
				Objects:            objects,
				ExpectedGeneration: expectedGen,
				CurrentGeneration:  p.s.store.generations["main"],
			}
		}
	}
	return nil
}

func buildChangeSummary(ctx context.Context, rootID string, baseGen int64, in *stagedInspect, changes StagedChanges) (StagedChangeSummary, error) {
	summary := StagedChangeSummary{
		RootID:         rootID,
		BaseGeneration: baseGen,
		PriorRows:      map[string]int64{},
		ResultingRows:  map[string]int64{},
		Sequences:      maps.Clone(in.stagedSeq),
		Recreated:      map[string]bool{},
	}
	allObjs := map[string]bool{}
	for k := range in.destObjs {
		allObjs[k] = true
	}
	for k := range in.stagedObjs {
		allObjs[k] = true
	}
	for _, k := range slices.Sorted(maps.Keys(allObjs)) {
		do, inDest := in.destObjs[k]
		so, inStaged := in.stagedObjs[k]
		switch {
		case !inDest && inStaged:
			summary.Created = append(summary.Created, so.Name)
			if so.Type == "table" {
				summary.ResultingRows[so.Name] = in.stagedTables[schema.Fold(so.Name)].RowCount
			}
		case inDest && !inStaged:
			summary.Dropped = append(summary.Dropped, do.Name)
			summary.Destructive = true
			if do.Type == "table" {
				summary.PriorRows[do.Name] = in.destTables[schema.Fold(do.Name)].RowCount
			}
		case inDest && inStaged:
			fold := schema.Fold(so.Name)
			if so.Type == "table" {
				dt, st := in.destTables[fold], in.stagedTables[fold]
				recreated := in.droppedTables[fold]
				if recreated {
					summary.Recreated[fold] = true
				}
				if in.changedTables[fold] {
					summary.Changed = append(summary.Changed, so.Name)
					summary.PriorRows[so.Name] = dt.RowCount
					summary.ResultingRows[so.Name] = st.RowCount
					if recreated || dt.SQL != st.SQL || st.RowCount < dt.RowCount {
						summary.Destructive = true
					} else if dt.RowCount > 0 {
						preserved, err := baseRowsPreserved(ctx, in.dest, in.staged, dt)
						if err != nil {
							return summary, err
						}
						if !preserved {
							summary.Destructive = true
						}
					}
				}
			} else if do.SQL != so.SQL {
				summary.Changed = append(summary.Changed, so.Name)
				summary.Destructive = true
			}
		}
	}
	slices.Sort(summary.Created)
	slices.Sort(summary.Changed)
	slices.Sort(summary.Dropped)

	raw, err := json.Marshal(struct {
		StagedChangeSummary
		Changeset []byte
	}{summary, changes.Changeset})
	if err != nil {
		return summary, err
	}
	summary.Digest = fmt.Sprintf("%x", sha256.Sum256(raw))
	return summary, nil
}

func baseRowsPreserved(ctx context.Context, dest, staged *sql.Conn, ti tableInfo) (bool, error) {
	baseRows, err := tableRowSnapshot(ctx, dest, ti, "")
	if err != nil {
		return false, err
	}
	stagedRows, err := tableRowSnapshot(ctx, staged, ti, "")
	if err != nil {
		return false, err
	}
	counts := make(map[string]int, len(stagedRows))
	for _, r := range stagedRows {
		counts[r]++
	}
	for _, r := range baseRows {
		if counts[r] == 0 {
			return false, nil
		}
		counts[r]--
	}
	return true, nil
}

func buildStagedWrite(summary StagedChangeSummary) Write {
	effects := map[string]string{}
	for _, name := range summary.Created {
		effects[name] = "create"
	}
	for _, name := range summary.Changed {
		effects[name] = "update"
	}
	for _, name := range summary.Dropped {
		effects[name] = "drop"
	}
	peers := map[string]int64{}
	for id, gen := range summary.Review.InvocationBases {
		if id != summary.RootID {
			peers[id] = gen
		}
	}
	revCopy := summary.Review
	return Write{
		RootID:        summary.RootID,
		Generation:    summary.BaseGeneration,
		Objects:       summary.AllObjects(),
		Effects:       effects,
		PriorRows:     maps.Clone(summary.PriorRows),
		ResultingRows: maps.Clone(summary.ResultingRows),
		Peers:         peers,
		Destructive:   summary.Destructive,
		Digest:        summary.Digest,
		SQL:           "PUBLISH_STAGED " + summary.Digest,
		Sources:       []Source{{Root: summary.RootID, Relation: "workspace"}},
		Review:        &revCopy,
	}
}

func (p *stagedPublisher) importStaged(
	ctx context.Context,
	w Write,
	outbox *OverlayOutboxEntry,
	beforeStep func(context.Context, string) error,
) error {
	s := p.s
	if err := s.store.acquireWriter(ctx); err != nil {
		return err
	}
	if _, err := s.store.c.ExecContext(ctx, "PRAGMA foreign_keys=OFF; BEGIN IMMEDIATE"); err != nil {
		return err
	}
	if err := s.store.pin(ctx); err != nil {
		return err
	}
	if err := p.verifyBase(ctx, p.summary.AllObjects()); err != nil {
		return err
	}
	if p.summary.Destructive {
		if err := s.store.checkpoint(ctx, w); err != nil {
			return err
		}
	}
	if err := p.applyStagedObjects(ctx); err != nil {
		return err
	}
	if err := p.reconcileStagedProvenance(ctx); err != nil {
		return err
	}
	var fkInvalid bool
	if err := s.store.c.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check)").Scan(&fkInvalid); err != nil {
		return err
	}
	if fkInvalid {
		return fail(Execution, "inconsistent foreign keys after staged import")
	}
	if _, err := s.store.c.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
		return err
	}
	if outbox != nil {
		if _, err := s.store.c.ExecContext(ctx, "INSERT OR REPLACE INTO main.howl_outbox VALUES(?,?)", outbox.ID, string(outbox.Payload)); err != nil {
			return err
		}
	}
	deps := proof{}
	deps.add(Source{Root: s.store.leases["main"].RootID, Relation: "workspace"})
	s.store.tx.mark(deps)
	s.result.recordSources(deps)
	if err := callStepHook(ctx, beforeStep, "commit"); err != nil {
		return err
	}
	return s.finish(ctx, "COMMIT")
}

func (p *stagedPublisher) applyStagedObjects(ctx context.Context) error {
	s, in, changes, summary := p.s, p.in, p.changes, p.summary
	recreateOrDrop := map[string]bool{}
	changesetTables := map[string]bool{}
	var toCreate []tableInfo

	for _, k := range slices.Sorted(maps.Keys(in.destTables)) {
		dt := in.destTables[k]
		st, inStaged := in.stagedTables[k]
		if !inStaged {
			recreateOrDrop[k] = true
			continue
		}
		if dt.SQL != st.SQL || in.droppedTables[k] {
			recreateOrDrop[k] = true
			toCreate = append(toCreate, st)
			continue
		}
		if in.changedTables[k] {
			changesetTables[k] = true
		}
	}
	for _, k := range slices.Sorted(maps.Keys(in.stagedTables)) {
		if _, inDest := in.destTables[k]; !inDest {
			toCreate = append(toCreate, in.stagedTables[k])
		}
	}

	if err := p.dropRemovedDependents(ctx, recreateOrDrop); err != nil {
		return err
	}
	for _, k := range slices.Sorted(maps.Keys(recreateOrDrop)) {
		dt := in.destTables[k]
		// #nosec G202 -- quote escapes the verified table name.
		if _, err := s.store.c.ExecContext(ctx, "DROP TABLE IF EXISTS main."+quote(dt.Name)); err != nil {
			return err
		}
	}
	if len(changes.Changeset) > 0 && len(changesetTables) > 0 {
		err := sqlconn.Access(s.store.c, func(raw sqlconn.Control) error {
			return raw.ApplyChangesetFiltered(changes.Changeset, func(table string) bool {
				return changesetTables[schema.Fold(table)]
			})
		})
		if err != nil {
			return &ConflictError{
				Reason:             "changeset_conflict",
				Objects:            summary.AllObjects(),
				ExpectedGeneration: summary.BaseGeneration,
				CurrentGeneration:  s.store.generations["main"],
			}
		}
	}
	for _, ti := range toCreate {
		if err := p.execAgentDDL(ctx, ti.SQL); err != nil {
			return err
		}
		if err := copyValues(ctx, in.staged, s.store.c, ti.Name, ti.Name); err != nil {
			return err
		}
	}
	if err := p.createStagedDependents(ctx, recreateOrDrop); err != nil {
		return err
	}
	return p.reconcileSequences(ctx, changesetTables)
}

func (p *stagedPublisher) dropRemovedDependents(ctx context.Context, recreateOrDrop map[string]bool) error {
	s, in := p.s, p.in
	for _, kind := range []string{"trigger", "view", "index"} {
		for _, k := range slices.Sorted(maps.Keys(in.destObjs)) {
			do := in.destObjs[k]
			if do.Type != kind {
				continue
			}
			so, inStaged := in.stagedObjs[k]
			if inStaged && do.SQL == so.SQL && !recreateOrDrop[schema.Fold(do.TblName)] {
				continue
			}
			// #nosec G202 -- kind is from closed list; quote escapes verified name.
			if _, err := s.store.c.ExecContext(ctx, "DROP "+strings.ToUpper(kind)+" IF EXISTS main."+quote(do.Name)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *stagedPublisher) createStagedDependents(ctx context.Context, recreateOrDrop map[string]bool) error {
	in := p.in
	for _, kind := range []string{"index", "view", "trigger"} {
		for _, k := range slices.Sorted(maps.Keys(in.stagedObjs)) {
			so := in.stagedObjs[k]
			if so.Type != kind {
				continue
			}
			do, inDest := in.destObjs[k]
			if inDest && do.SQL == so.SQL && !recreateOrDrop[schema.Fold(so.TblName)] {
				continue
			}
			if err := p.execAgentDDL(ctx, so.SQL); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *stagedPublisher) execAgentDDL(ctx context.Context, ddl string) error {
	s := p.s
	toks, _, err := sqlconn.Lex(s.store.c, ddl)
	if err != nil {
		return err
	}
	plan, err := s.store.policy.Compile(s.store.c, ddl, toks)
	if err != nil {
		return err
	}
	if !plan.DDL || plan.Intent != "" {
		return fail(Admission, "unexpected staged DDL")
	}
	if err := sqlconn.Authorize(s.store.c, plan.Check); err != nil {
		return err
	}
	_, step := s.store.c.ExecContext(ctx, ddl)
	return errors.Join(step, sqlconn.Authorize(s.store.c, nil))
}

func (p *stagedPublisher) reconcileSequences(ctx context.Context, changesetTables map[string]bool) error {
	s, in := p.s, p.in
	if len(in.stagedSeq) == 0 {
		return nil
	}
	var seqExists bool
	if err := s.store.c.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name='sqlite_sequence')").Scan(&seqExists); err != nil {
		return err
	}
	if !seqExists {
		return nil
	}
	for _, k := range slices.Sorted(maps.Keys(changesetTables)) {
		st := in.stagedTables[k]
		stagedVal, ok := in.stagedSeq[st.Name]
		if !ok {
			continue
		}
		target := stagedVal
		if destVal, hasDest := in.destSeq[st.Name]; hasDest && destVal > target {
			target = destVal
		}
		if _, err := s.store.c.ExecContext(ctx, "DELETE FROM main.sqlite_sequence WHERE name=?", st.Name); err != nil {
			return err
		}
		if _, err := s.store.c.ExecContext(ctx, "INSERT INTO main.sqlite_sequence VALUES(?,?)", st.Name, target); err != nil {
			return err
		}
	}
	return nil
}

func (p *stagedPublisher) reconcileStagedProvenance(ctx context.Context) error {
	s, in, summary := p.s, p.in, p.summary
	if _, err := s.store.c.ExecContext(ctx, "DELETE FROM main.howl_objects WHERE name NOT IN (SELECT name FROM main.sqlite_schema)"); err != nil {
		return err
	}
	deps := proof{}
	deps.add(Source{Root: s.store.leases["main"].RootID, Relation: "workspace"})
	evidenceJSON, err := json.Marshal(deps.ordered())
	if err != nil {
		return err
	}
	nextGen := s.store.generations["main"] + 1
	affected := map[string]bool{}
	for _, name := range summary.Created {
		affected[schema.Fold(name)] = true
	}
	for _, name := range summary.Changed {
		affected[schema.Fold(name)] = true
	}
	for _, k := range slices.Sorted(maps.Keys(in.stagedObjs)) {
		so := in.stagedObjs[k]
		if !affected[schema.Fold(so.Name)] {
			continue
		}
		if _, err := s.store.c.ExecContext(ctx, "INSERT OR REPLACE INTO main.howl_objects VALUES(?,?,?,?)", so.Name, so.Type, nextGen, string(evidenceJSON)); err != nil {
			return err
		}
	}
	return nil
}

// ReadOverlayOutbox returns pending file-overlay outbox entries persisted in
// main.howl_outbox.
func ReadOverlayOutbox(ctx context.Context, in Invocation) ([]OverlayOutboxEntry, error) {
	var out []OverlayOutboxEntry
	_, err := runTransfer(ctx, in, func(ctx context.Context, s *session) error {
		rows, err := s.store.c.QueryContext(ctx, "SELECT id, payload FROM main.howl_outbox WHERE id LIKE 'overlay:%' ORDER BY rowid")
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var e OverlayOutboxEntry
			var payload string
			if err := rows.Scan(&e.ID, &payload); err != nil {
				return err
			}
			e.Payload = []byte(payload)
			out = append(out, e)
		}
		return rows.Err()
	})
	return out, err
}

// ReadCommitReceipt inspects main.howl_commits for an operation's committed
// generation so crash recovery can verify whether a root transaction landed.
func ReadCommitReceipt(ctx context.Context, in Invocation, operationID string) (int64, bool, error) {
	if strings.TrimSpace(operationID) == "" {
		return 0, false, fail(Admission, "missing operation id")
	}
	var gen int64
	var found bool
	_, err := runTransfer(ctx, in, func(ctx context.Context, s *session) error {
		err := s.store.c.QueryRowContext(ctx, "SELECT generation FROM main.howl_commits WHERE operation=? ORDER BY ordinal DESC LIMIT 1", operationID).Scan(&gen)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	})
	return gen, found, err
}

// DeleteOverlayOutbox removes a settled file-overlay outbox entry from
// main.howl_outbox.
func DeleteOverlayOutbox(ctx context.Context, in Invocation, id string) error {
	if !strings.HasPrefix(id, OverlayOutboxPrefix) {
		return fail(Admission, "invalid overlay outbox identity")
	}
	_, err := runTransfer(ctx, in, func(ctx context.Context, s *session) error {
		if err := s.store.acquireWriter(ctx); err != nil {
			return err
		}
		defer s.store.releaseWriter()
		return s.store.in.Broker.Guard(ctx, []string{s.store.leases["main"].RootID}, func() error {
			_, err := s.store.c.ExecContext(ctx, "DELETE FROM main.howl_outbox WHERE id=?", id)
			return err
		})
	})
	return err
}
