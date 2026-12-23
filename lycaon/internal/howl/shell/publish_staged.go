package shell

import (
	"context"
	"database/sql"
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
	sources        proof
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
		summary, err = buildChangeSummary(ctx, s.store.leases["main"].RootID, s.store.generations["main"], in)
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
		summary, err := buildChangeSummary(ctx, s.store.leases["main"].RootID, s.store.generations["main"], in)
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
		s.store.stagedInputs = changes.Inputs
		if err := s.store.authorize(ctx, summary.sources); err != nil {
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
			switch {
			case errors.Is(err, ErrReviewPending):
				summary.Review.Decision = ReviewDecisionPending
			case Kind(err) == ReviewDenied:
				summary.Review.Decision = ReviewDecisionDenied
			default:
				summary.Review.Decision = ReviewDecisionRequired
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
		rebuilt, err := buildChangeSummary(ctx, s.store.leases["main"].RootID, s.store.generations["main"], in)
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
		s.store.stagedInputs = changes.Inputs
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

func buildChangeSummary(ctx context.Context, rootID string, baseGen int64, in *stagedInspect) (StagedChangeSummary, error) {
	summary := StagedChangeSummary{
		RootID:         rootID,
		BaseGeneration: baseGen,
		PriorRows:      map[string]int64{},
		ResultingRows:  map[string]int64{},
		Sequences:      maps.Clone(in.stagedSeq),
		Recreated:      map[string]bool{},
	}
	deps, err := in.evidence(rootID)
	if err != nil {
		return summary, err
	}
	summary.sources = deps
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
			if do.Type == "table" {
				dt := in.destTables[schema.Fold(do.Name)]
				summary.PriorRows[do.Name] = dt.RowCount
				kept, err := in.keptUnderNewName(ctx, dt)
				if err != nil {
					return summary, err
				}
				summary.Destructive = summary.Destructive || !kept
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
					preserved, err := baseRowsPreserved(ctx, in, dt, st)
					if err != nil {
						return summary, err
					}
					if !preserved || recreated && dt.RowCount > 0 {
						summary.Destructive = true
					}
				}
			} else if do.SQL != so.SQL {
				summary.Changed = append(summary.Changed, so.Name)
			}
		}
	}
	slices.Sort(summary.Created)
	slices.Sort(summary.Changed)
	slices.Sort(summary.Dropped)

	return summary, nil
}

// baseRowsPreserved reports whether every saved row survives with its row
// identity and its saved values in the same leading columns. Added columns
// and renames keep rows; only a removed or replaced value needs approval, the
// same boundary the shell draws for one statement.
func baseRowsPreserved(ctx context.Context, in *stagedInspect, dt, st tableInfo) (bool, error) {
	if dt.RowCount == 0 {
		return true, nil
	}
	if st.RowCount < dt.RowCount {
		return false, nil
	}
	saved, savedID, err := orderedStoredColumns(ctx, in.dest, dt)
	if err != nil {
		return false, err
	}
	staged, stagedID, err := orderedStoredColumns(ctx, in.staged, st)
	if err != nil {
		return false, err
	}
	if len(staged) < len(saved) || (savedID == "") != (stagedID == "") {
		return false, nil
	}
	staged = staged[:len(saved)]
	if savedID != "" {
		saved, staged = append(saved, savedID), append(staged, stagedID)
	}
	baseRows, err := rowDigests(ctx, in.dest, dt.Name, saved, "")
	if err != nil {
		return false, err
	}
	stagedRows, err := rowDigests(ctx, in.staged, st.Name, staged, "")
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

// orderedStoredColumns separates the addressable rowid storedColumns appends
// from the declared columns, so positions compare across an added column.
func orderedStoredColumns(ctx context.Context, c *sql.Conn, ti tableInfo) ([]string, string, error) {
	cols, err := storedColumns(ctx, c, ti.Name)
	if err != nil {
		return nil, "", err
	}
	if alias, _ := observableRowIDAlias(ti); alias != "" {
		return cols[:len(cols)-1], alias, nil
	}
	return cols, "", nil
}

// keptUnderNewName recognizes a renamed table by its rows. An empty table
// has nothing to keep.
func (in *stagedInspect) keptUnderNewName(ctx context.Context, dt tableInfo) (bool, error) {
	if dt.RowCount == 0 {
		return true, nil
	}
	for _, name := range slices.Sorted(maps.Keys(in.stagedTables)) {
		if _, existed := in.destTables[name]; existed {
			continue
		}
		kept, err := baseRowsPreserved(ctx, in, dt, in.stagedTables[name])
		if err != nil || kept {
			return kept, err
		}
	}
	return false, nil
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
		Sources:       summary.sources.ordered(),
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
	if err := p.verifyImported(ctx); err != nil {
		return err
	}
	if err := p.publishEvidence(ctx); err != nil {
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
		if err := s.store.writeOverlayOutbox(ctx, *outbox); err != nil {
			return err
		}
	}
	s.store.tx.mark(p.summary.sources)
	s.result.recordSources(p.summary.sources)
	if err := callStepHook(ctx, beforeStep, "commit"); err != nil {
		return err
	}
	return s.finish(ctx, "COMMIT")
}

func (p *stagedPublisher) applyStagedObjects(ctx context.Context) error {
	in := p.in
	rebuild := map[string]bool{}
	replay := map[string]bool{}
	for k, dt := range in.destTables {
		st, kept := in.stagedTables[k]
		switch {
		case !kept || dt.SQL != st.SQL || in.droppedTables[k]:
			rebuild[k] = true
		case in.changedTables[k]:
			replay[k] = true
		}
	}
	if err := p.dropReplaced(ctx, rebuild); err != nil {
		return err
	}
	missed, err := p.replayChangeset(ctx, replay)
	if err != nil {
		return err
	}
	if len(missed) > 0 {
		maps.Copy(rebuild, missed)
		if err := p.dropReplaced(ctx, missed); err != nil {
			return err
		}
	}
	for _, k := range slices.Sorted(maps.Keys(in.stagedTables)) {
		if _, saved := in.destTables[k]; saved && !rebuild[k] {
			continue
		}
		ti := in.stagedTables[k]
		if err := p.execAgentDDL(ctx, ti.SQL); err != nil {
			return err
		}
		if err := copyValues(ctx, in.staged, p.s.store.c, ti.Name, ti.Name); err != nil {
			return err
		}
	}
	if err := p.createStagedDependents(ctx, rebuild); err != nil {
		return err
	}
	return p.reconcileSequences(ctx)
}

func (p *stagedPublisher) dropReplaced(ctx context.Context, tables map[string]bool) error {
	if err := p.dropRemovedDependents(ctx, tables); err != nil {
		return err
	}
	for _, k := range slices.Sorted(maps.Keys(tables)) {
		// #nosec G202 -- quote escapes the verified table name.
		if _, err := p.s.store.c.ExecContext(ctx, "DROP TABLE IF EXISTS main."+quote(p.in.destTables[k].Name)); err != nil {
			return err
		}
	}
	return nil
}

// replayChangeset applies recorded row changes in place and returns the
// tables they did not reproduce. A changeset recorded across a schema that
// was later changed back omits its rows. Those tables are rebuilt from the
// staged image instead.
func (p *stagedPublisher) replayChangeset(ctx context.Context, tables map[string]bool) (map[string]bool, error) {
	if len(tables) == 0 {
		return nil, nil
	}
	c := p.s.store.c
	if err := p.s.store.openStatement(ctx); err != nil {
		return nil, err
	}
	applied := sqlconn.Access(c, func(raw sqlconn.Control) error {
		return raw.ApplyChangesetFiltered(p.changes.Changeset, func(table string) bool { return tables[schema.Fold(table)] })
	})
	missed := map[string]bool{}
	for k := range tables {
		same := applied == nil
		if same {
			var err error
			if same, err = tablesEqual(ctx, c, p.in.staged, p.in.stagedTables[k]); err != nil {
				return nil, errors.Join(err, p.s.store.closeStatement(ctx, false))
			}
		}
		if !same {
			missed[k] = true
		}
	}
	// Undo everything on any miss so no table keeps a partial replay.
	if len(missed) > 0 {
		missed = tables
	}
	return missed, p.s.store.closeStatement(ctx, len(missed) == 0)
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
			// Every trigger goes: its effects are already in the staged rows,
			// and imported rows must not run it again.
			if kind != "trigger" && inStaged && do.SQL == so.SQL && !recreateOrDrop[schema.Fold(do.TblName)] {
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
			if kind != "trigger" && inDest && do.SQL == so.SQL && !recreateOrDrop[schema.Fold(so.TblName)] {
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

// reconcileSequences keeps the AUTOINCREMENT high-water mark of every
// changed table, including rows the invocation inserted and removed.
func (p *stagedPublisher) reconcileSequences(ctx context.Context) error {
	c, in := p.s.store.c, p.in
	var exists bool
	if err := c.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name='sqlite_sequence')").Scan(&exists); err != nil || !exists {
		return err
	}
	for _, k := range slices.Sorted(maps.Keys(in.stagedTables)) {
		if !in.changedTables[k] {
			continue
		}
		name := in.stagedTables[k].Name
		if _, err := c.ExecContext(ctx, "DELETE FROM main.sqlite_sequence WHERE name=?", name); err != nil {
			return err
		}
		if seq, ok := in.stagedSeq[name]; ok {
			if _, err := c.ExecContext(ctx, "INSERT INTO main.sqlite_sequence VALUES(?,?)", name, seq); err != nil {
				return err
			}
		}
	}
	return nil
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
