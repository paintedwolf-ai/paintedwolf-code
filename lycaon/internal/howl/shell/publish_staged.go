package shell

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"modernc.org/sqlite"
)

// StagedChangeSummary is the computed change set of one staged root against
// its committed base, used for preflight and receipts.
type StagedChangeSummary struct {
	RootID         string
	BaseGeneration int64
	Created        []string
	Changed        []string
	Dropped        []string
	PriorRows      map[string]int64
	ResultingRows  map[string]int64
	Sequences      map[string]int64
	Digest         string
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
	Invocation Invocation
	Stage      Staging
}

// PreparedStagedPublish is the verified plan produced by PreflightStaged
// before any destination database is mutated.
type PreparedStagedPublish struct {
	Summary StagedChangeSummary
	Empty   bool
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
	_, err = runStaged(ctx, req.Invocation, func(ctx context.Context, s *session) error {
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
		summary.Digest = stagedChangeDigest(summary, in)
		if len(summary.Created) == 0 && len(summary.Changed) == 0 && len(summary.Dropped) == 0 && !changes.SequenceChanged {
			empty = true
		}
		return nil
	})
	return summary, empty, err
}

// PreflightStaged computes and verifies the staged change set for one staged
// root without mutating the destination database.
func PreflightStaged(ctx context.Context, req PublishStagedRequest) (*PreparedStagedPublish, error) {
	if req.Stage == nil {
		return nil, fail(Admission, "missing staged namespace")
	}
	changes, err := req.Stage.Changes()
	if err != nil {
		return nil, err
	}
	if changes.Empty() {
		return &PreparedStagedPublish{Empty: true}, nil
	}
	var prepared PreparedStagedPublish
	_, err = runStaged(ctx, req.Invocation, func(ctx context.Context, s *session) error {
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
		summary, err := buildChangeSummary(ctx, s.store.leases["main"].RootID, s.store.generations["main"], in)
		if err != nil {
			return err
		}
		summary.Digest = stagedChangeDigest(summary, in)
		prepared.Summary = summary

		if err := in.checkShapes(ctx); err != nil {
			return err
		}
		if len(summary.Created) == 0 && len(summary.Changed) == 0 && len(summary.Dropped) == 0 && !changes.SequenceChanged {
			prepared.Empty = true
			return nil
		}

		s.store.stagedInputs = changes.Inputs
		return s.store.authorize(ctx, summary.sources)
	})
	if err != nil {
		return &prepared, err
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
	if prepared.Empty {
		return Result{}, prepared.Summary, nil
	}
	if req.Stage == nil {
		return Result{Status: 1}, prepared.Summary, fail(Admission, "missing staged namespace")
	}
	changes, err := req.Stage.Changes()
	if err != nil {
		return Result{Status: 1}, prepared.Summary, err
	}
	summary := prepared.Summary
	res, err := runStaged(ctx, req.Invocation, func(ctx context.Context, s *session) error {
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
		rebuilt.Digest = stagedChangeDigest(rebuilt, in)
		if rebuilt.Digest != summary.Digest {
			return fail(Stale, "staged change set changed after preflight")
		}
		pub.in = in
		s.store.stagedInputs = changes.Inputs
		return pub.importStaged(ctx)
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

func buildChangeSummary(_ context.Context, rootID string, baseGen int64, in *stagedInspect) (StagedChangeSummary, error) {
	summary := StagedChangeSummary{
		RootID:         rootID,
		BaseGeneration: baseGen,
		PriorRows:      map[string]int64{},
		ResultingRows:  map[string]int64{},
		Sequences:      maps.Clone(in.stagedSeq),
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
			}
		case inDest && inStaged:
			fold := schema.Fold(so.Name)
			if so.Type == "table" {
				dt, st := in.destTables[fold], in.stagedTables[fold]
				if in.changedTables[fold] {
					summary.Changed = append(summary.Changed, so.Name)
					summary.PriorRows[so.Name] = dt.RowCount
					summary.ResultingRows[so.Name] = st.RowCount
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

func (p *stagedPublisher) importStaged(ctx context.Context) error {
	s := p.s
	if err := s.store.acquireWriter(ctx); err != nil {
		return err
	}
	if _, err := s.store.c.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return err
	}
	if err := sqlconn.Change(ctx, s.store.c, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	if err := s.store.pin(ctx); err != nil {
		return err
	}
	if err := p.verifyBase(ctx, p.summary.AllObjects()); err != nil {
		return err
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
	s.store.tx.mark(p.summary.sources)
	s.result.recordSources(p.summary.sources)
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
		if err := p.s.execAgentDDL(ctx, ti.SQL); err != nil {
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
			if err := p.s.execAgentDDL(ctx, so.SQL); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *session) execAgentDDL(ctx context.Context, ddl string) error {
	toks, _, err := sqlconn.Lex(s.store.c, ddl)
	if err != nil {
		return err
	}
	plan, err := s.store.policy.Compile(ctx, s.store.c, ddl, toks)
	if err != nil {
		return err
	}
	if !plan.DDL {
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

func runStaged(ctx context.Context, in Invocation, fn func(context.Context, *session) error) (result Result, err error) {
	defer func() {
		if err != nil {
			err = stopped(ctx, err)
			result.Status = 1
		} else if result.Partial() {
			result.Status = 3
		}
	}()
	if in.Stderr == nil {
		in.Stderr = io.Discard
	}
	if len(in.Args) != 1 || in.OperationID == "" {
		return result, errors.New("expected one target database")
	}
	s, err := openWorkspace(ctx, in, in.Args[0], false)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, s.close(ctx)) }()
	if s.store.policy.ReadOnly {
		return result, fail(ReadOnly, "read-only database")
	}
	err = fn(ctx, s)
	return s.result, err
}

func stagedChangeDigest(summary StagedChangeSummary, in *stagedInspect) string {
	h := sha256.New()
	fmt.Fprintf(h, "root=%s\x00gen=%d\x00", summary.RootID, summary.BaseGeneration)
	for _, label := range []struct {
		name  string
		items []string
	}{
		{"created", summary.Created},
		{"changed", summary.Changed},
		{"dropped", summary.Dropped},
	} {
		fmt.Fprintf(h, "%s:", label.name)
		for _, item := range label.items {
			fmt.Fprintf(h, "%s\x00", item)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(summary.PriorRows)) {
		fmt.Fprintf(h, "prior:%s=%d\x00", k, summary.PriorRows[k])
	}
	for _, k := range slices.Sorted(maps.Keys(summary.ResultingRows)) {
		fmt.Fprintf(h, "result:%s=%d\x00", k, summary.ResultingRows[k])
	}
	for _, k := range slices.Sorted(maps.Keys(summary.Sequences)) {
		fmt.Fprintf(h, "seq:%s=%d\x00", k, summary.Sequences[k])
	}
	if in != nil {
		for _, k := range slices.Sorted(maps.Keys(in.stagedTables)) {
			fmt.Fprintf(h, "sql:%s=%s\x00", k, in.stagedTables[k].SQL)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}
