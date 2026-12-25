package app

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/gitrelations"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/scope"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const watchFingerprint = "live"

// watchReadFixture evaluates watches over one session's managed databases with
// record readers the test supplies.
type watchReadFixture struct {
	store     *db.Store
	boundary  *sandbox.Boundary
	tools     tools.ToolContext
	root      string // operand of the project root's database
	catalog   sqlshape.CatalogView
	evaluator *appWatchQueryEvaluator
	route     queryengine.RouteContext
}

func newWatchReadFixture(t *testing.T, bind func(rowIdentity) *recordrelations.Readers, kinds ...recordrelations.Kind) *watchReadFixture {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	root := filepath.Join(dir, "repo")
	testutil.FailErr(t, "root dir", os.Mkdir(root, 0o755))
	testutil.FailErr(t, "root file", os.WriteFile(filepath.Join(root, "a.txt"), []byte("a\n"), 0o644))
	gittest.InitCommit(t, root, "first")
	testutil.FailErr(t, "changed file", os.WriteFile(filepath.Join(root, "a.txt"), []byte("b\n"), 0o644))

	store, err := db.OpenWithOptions(ctx, filepath.Join(dir, "host.db"), db.UpgradeHooks{}, db.StoreOptions{FastTestSync: true})
	testutil.FailErr(t, "open store", err)
	t.Cleanup(func() { _ = store.Close() })
	testdbseed.InsertProject(t, store, testdbseed.DefaultProjectID)
	testdbseed.InsertProjectRoot(t, store, testdbseed.DefaultProjectID, root)
	sessions, projects := sessionstore.NewSQL(store), project.NewSQLRegistry(store)
	proj, err := projects.Get(ctx, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "project", err)
	sess, err := sessions.Sessions.Create(ctx, wire.CreateSessionRequest{ProjectID: proj.ID, Posture: wire.SessionPostureBuild}, proj.ID)
	testutil.FailErr(t, "session", err)

	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{
		ID: "coordinator", Tools: map[string]bool{"command": true}, CommandEffects: toolcontract.AllCommandEffects(), Records: kinds,
	}})
	workspace := scope.New(sessions.Sessions)
	workspace.SetProjects(projects)
	folders := scratch.New(filepath.Join(dir, "scratch"))
	folders.BindNames(sessions.Sessions)
	testutil.FailErr(t, "bind databases", workspace.BindDatabases(ctx, folders, boundary))
	t.Cleanup(func() { _ = workspace.CloseDatabases() })
	frame := workspace.DatabaseFrame(ctx, sess, "coordinator")
	if frame == nil {
		t.Fatal("no managed database frame")
	}

	f := &watchReadFixture{
		store: store, boundary: boundary, catalog: queryengine.NewRecordRelationsCatalog(queryengine.CatalogAdapterOptions{}),
		route: queryengine.RouteContext{ProjectID: proj.ID, SessionID: sess.ID, OwnerID: sess.ID, Role: "coordinator", VisibilityFingerprint: watchFingerprint},
		tools: tools.ToolContext{
			Identity: tools.InvocationIdentity{ProjectID: proj.ID, SessionID: sess.ID, RootSessionID: sess.ID, Agent: "coordinator"},
			Source:   tools.InvocationSource{SourceWorkspaceKind: wire.SourceWorkspaceKindProject, ReadOnly: true},
		},
	}
	for _, r := range proj.Roots {
		if r.Kind != project.RootKindOutside {
			f.tools.Source.ActiveRootID = r.ID
			f.tools.Source.Roots = []projectroot.RootRef{{ID: r.ID, Label: r.Label, Path: r.Path}}
		}
	}
	for _, entry := range frame.Entries() {
		if entry.RootID() == f.tools.Source.ActiveRootID && !entry.Records() {
			f.root = queryengine.DatabaseAddressPrefix + entry.Name
		}
	}
	readers := bind(rowIdentity{"SessionId": sess.ID, "RootId": f.tools.Source.ActiveRootID, "WorkerId": ""})
	f.tools.Host.Databases = frame
	f.tools.Host.RecordsApprovalGate = settings.NewRuleApprovalGate(nil, settingstest.EmptySources())
	f.tools.Host.SessionScratchDir = filepath.Join(dir, "scratch")
	f.tools.Host.RecordReaders = readers
	f.tools.Host.RootRecordReaders = func(string, string) *recordrelations.Readers { return readers }
	f.evaluator = f.newEvaluator()
	return f
}

func (f *watchReadFixture) newEvaluator() *appWatchQueryEvaluator {
	return newAppWatchQueryEvaluator(appWatchEvaluatorConfig{
		hostDB: f.store, catalog: f.catalog,
		open: func(ctx context.Context, _ queryengine.RouteContext) (*watchSource, error) {
			return newWatchSource(ctx, f.tools, f.boundary)
		},
		liveResolve: func(context.Context, *queryengine.Subscription) (queryengine.RouteContext, error) {
			return f.route, nil
		},
	})
}

func (f *watchReadFixture) request(database, statement string) sqlshape.AnalyzeRequest {
	return sqlshape.AnalyzeRequest{SQL: statement, Mode: sqlshape.ModeSatisfied, Database: database}
}

// admit authorizes and analyzes a statement as registration does.
func (f *watchReadFixture) admit(t *testing.T, req sqlshape.AnalyzeRequest) (*sqlshape.Analysis, *sqlshape.Refusal) {
	t.Helper()
	facts, err := f.evaluator.Authorize(t.Context(), f.route, req)
	testutil.FailErr(t, "authorize "+req.SQL, err)
	return sqlshape.Analyze(req, f.catalog, facts)
}

func (f *watchReadFixture) subscription(t *testing.T, req sqlshape.AnalyzeRequest) *queryengine.Subscription {
	t.Helper()
	analysis, refusal := f.admit(t, req)
	if refusal != nil {
		t.Fatalf("%s refused: %v", req.SQL, refusal)
	}
	return &queryengine.Subscription{Route: f.route, Request: req, Analysis: analysis}
}

// managedRows runs a statement on a plain managed reader.
func (f *watchReadFixture) managedRows(t *testing.T, database, statement string) [][]sqlshape.ParamValue {
	t.Helper()
	source, err := newWatchSource(t.Context(), f.tools, f.boundary)
	testutil.FailErr(t, "managed source", err)
	path, _, err := source.lease(t.Context(), database)
	testutil.FailErr(t, "managed operand", err)
	reader, err := shell.OpenReader(source.scope(t.Context()), shell.Invocation{Args: []string{path}, Broker: source.broker, Budget: source.budget, OperationID: "managed"})
	testutil.FailErr(t, "managed reader", err)
	defer func() { _ = reader.Close() }()
	cursor, err := reader.Execute(statement, shell.Parameters{})
	testutil.FailErr(t, "managed "+statement, err)
	defer func() { _ = cursor.Close() }()
	var out [][]sqlshape.ParamValue
	for {
		row, err := cursor.Next()
		testutil.FailErr(t, "managed row", err)
		if row == nil {
			return out
		}
		values := make([]sqlshape.ParamValue, len(row))
		for i, v := range row {
			values[i] = anyToParamValue(v)
		}
		out = append(out, values)
	}
}

func (f *watchReadFixture) operand(relation recordrelations.Relation) string {
	if relation.Database == recordrelations.RecordsDatabase {
		return "$db/records.db"
	}
	return f.root
}

func subscribableRelations() []recordrelations.Relation {
	var out []recordrelations.Relation
	for _, relation := range recordrelations.All() {
		if relation.Watch != nil && relation.Watch.UnwatchableReason == "" {
			out = append(out, relation)
		}
	}
	return out
}

// rowIdentity holds, by row field, the values that make a row the session's own.
type rowIdentity map[string]string

func noReaders(rowIdentity) *recordrelations.Readers { return &recordrelations.Readers{} }

// oneRowReaders binds every record reader to one generated row of the session,
// optionally with a gap or a failure of each read.
func oneRowReaders(untrusted bool, during func() ([]recordrelations.Incomplete, error)) func(rowIdentity) *recordrelations.Readers {
	return func(identity rowIdentity) *recordrelations.Readers {
		readers := &recordrelations.Readers{}
		fields := reflect.ValueOf(readers).Elem()
		for i := range fields.NumField() {
			field := fields.Field(i)
			if field.Kind() != reflect.Func || !field.CanSet() {
				continue
			}
			result := field.Type().Out(0)
			field.Set(reflect.MakeFunc(field.Type(), func([]reflect.Value) []reflect.Value {
				var gaps []recordrelations.Incomplete
				var err error
				if during != nil {
					gaps, err = during()
				}
				rows := reflect.MakeSlice(result, 1, 1)
				fillRow(rows.Index(0), identity, untrusted)
				return []reflect.Value{rows, reflect.ValueOf(gaps), reflect.ValueOf(&err).Elem()}
			}))
		}
		return readers
	}
}

// oneGap is the gap every relation may report.
func oneGap() []recordrelations.Incomplete {
	return []recordrelations.Incomplete{{Reason: recordrelations.ReasonBudget, Subject: "rows", Count: 1}}
}

// fillRow gives each column a value that identifies the column.
func fillRow(row reflect.Value, identity rowIdentity, untrusted bool) {
	for i := range row.NumField() {
		field, name := row.Field(i), row.Type().Field(i).Name
		if field.Kind() == reflect.Pointer {
			field.Set(reflect.New(field.Type().Elem()))
			field = field.Elem()
		}
		switch field.Kind() {
		case reflect.String:
			value, ok := identity[name]
			if !ok {
				value = "value of " + name
			}
			field.SetString(value)
		case reflect.Int64:
			field.SetInt(int64(i + 1))
		case reflect.Float64:
			field.SetFloat(float64(i) + 0.5)
		case reflect.Bool:
			field.SetBool(untrusted)
		}
	}
}

// A watch and an ordinary managed query of the same statement return the same
// rows for every relation the catalog lets a session subscribe to.
func TestWatchAndManagedReadsReturnTheSameRows(t *testing.T) {
	f := newWatchReadFixture(t, oneRowReaders(false, nil), recordrelations.Kinds()...)
	for _, relation := range subscribableRelations() {
		t.Run(string(relation.Name), func(t *testing.T) {
			database, statement := f.operand(relation), "SELECT * FROM "+string(relation.Name)
			snap, err := f.evaluator.Evaluate(t.Context(), f.route, f.subscription(t, f.request(database, statement)))
			testutil.FailErr(t, "evaluate", err)
			watched := make([][]sqlshape.ParamValue, len(snap.Rows))
			for i, row := range snap.Rows {
				watched[i] = row.Values
				if row.Persistable != relation.Persistable {
					t.Errorf("row persistable = %v, catalog says %v", row.Persistable, relation.Persistable)
				}
			}
			managed := f.managedRows(t, database, statement)
			if len(managed) == 0 || !snap.Complete {
				t.Fatalf("managed rows = %d, complete = %v; the comparison needs data", len(managed), snap.Complete)
			}
			if !reflect.DeepEqual(watched, managed) {
				t.Fatalf("watch rows %+v\nmanaged rows %+v", watched, managed)
			}
		})
	}
}

// A relation whose owner is not bound is refused when a watch is created, so
// it cannot be mistaken for an empty relation.
func TestWatchRefusesRelationsWithoutAnOwner(t *testing.T) {
	f := newWatchReadFixture(t, noReaders, recordrelations.Kinds()...)
	for _, relation := range subscribableRelations() {
		if _, builtin := map[recordrelations.Name]bool{"git_refs": true, "git_status": true}[relation.Name]; builtin {
			continue
		}
		_, refusal := f.admit(t, f.request(f.operand(relation), "SELECT * FROM "+string(relation.Name)))
		if refusal == nil || refusal.CatalogReason != sqlshape.NonWatchableWithheld {
			t.Errorf("%s: refusal = %+v, want withheld", relation.Name, refusal)
		}
	}
}

// A profile's records reach limits its watches exactly as it limits queries.
func TestWatchKeepsRecordKindsWithheld(t *testing.T) {
	for _, relation := range subscribableRelations() {
		kinds := slices.DeleteFunc(recordrelations.Kinds(), func(kind recordrelations.Kind) bool { return kind == relation.Kind })
		if relation.Database != recordrelations.RecordsDatabase || relation.Kind == recordrelations.RootKind {
			continue
		}
		t.Run(string(relation.Name), func(t *testing.T) {
			f := newWatchReadFixture(t, oneRowReaders(false, nil), kinds...)
			// A profile may read a relation by a capability, without its kind.
			reach, err := recordaccess.Reach(t.Context(), f.tools, f.boundary)
			testutil.FailErr(t, "records reach", err)
			readable, _ := reach.CanReadObject(string(relation.Name), false)
			_, refusal := f.admit(t, f.request("$db/records.db", "SELECT * FROM "+string(relation.Name)))
			if withheld := refusal != nil && refusal.CatalogReason == sqlshape.NonWatchableWithheld; withheld == readable {
				t.Fatalf("a query may read it: %t; the watch is refused with %+v", readable, refusal)
			}
		})
	}
}

// A reader that fails or returns part of its rows never supports a complete
// result, whichever relation it serves.
func TestWatchNeverTreatsAFailedOrPartialReadAsComplete(t *testing.T) {
	failure := errors.New("owner unavailable")
	for name, during := range map[string]func() ([]recordrelations.Incomplete, error){
		"failed":  func() ([]recordrelations.Incomplete, error) { return nil, failure },
		"partial": func() ([]recordrelations.Incomplete, error) { return oneGap(), nil },
	} {
		f := newWatchReadFixture(t, oneRowReaders(false, during), recordrelations.Kinds()...)
		for _, relation := range subscribableRelations() {
			if relation.Name == "git_refs" || relation.Name == "git_status" {
				continue
			}
			t.Run(name+"/"+string(relation.Name), func(t *testing.T) {
				statement := "SELECT 1 WHERE (SELECT count(*) FROM " + string(relation.Name) + ") < 100"
				if name == "failed" {
					statement = "SELECT * FROM " + string(relation.Name)
				}
				snap, err := f.evaluator.Evaluate(t.Context(), f.route, f.subscription(t, f.request(f.operand(relation), statement)))
				if err == nil && snap.Complete {
					t.Fatalf("complete with %d rows", len(snap.Rows))
				}
			})
		}
	}
}

// Each branch of a UNION counts when it is complete, whatever the others are.
func TestWatchReadsTheCompleteBranchesOfAUnion(t *testing.T) {
	f := newWatchReadFixture(t, func(identity rowIdentity) *recordrelations.Readers {
		readers := oneRowReaders(false, nil)(identity)
		readers.ScanFindings = oneRowReaders(false, func() ([]recordrelations.Incomplete, error) { return oneGap(), nil })(identity).ScanFindings
		return readers
	}, recordrelations.Kinds()...)
	const incomplete = "SELECT 'findings' AS which, count(*) AS n FROM scan_findings HAVING count(*) < ?"
	for name, tc := range map[string]struct {
		statement string
		decided   []string
	}{
		"one is complete":           {incomplete + " UNION ALL SELECT 'runs', count(*) FROM scan_runs HAVING count(*) < ? ORDER BY which", []string{"runs"}},
		"the complete one is empty": {incomplete + " UNION ALL SELECT 'runs', count(*) FROM scan_runs HAVING count(*) > ?", nil},
		"none is complete":          {incomplete + " UNION " + incomplete, nil},
		"all are needed":            {"SELECT 'runs', 1 FROM scan_runs WHERE 1 < ? EXCEPT SELECT 'findings', 1 FROM scan_findings WHERE 1 < ?", nil},
	} {
		t.Run(name, func(t *testing.T) {
			req := f.request(f.root, tc.statement)
			req.Params = []sqlshape.ParamValue{sqlshape.IntParam(100), sqlshape.IntParam(50)}
			snap, err := f.evaluator.Evaluate(t.Context(), f.route, f.subscription(t, req))
			testutil.FailErr(t, "evaluate", err)
			var decided []string
			if snap.CompleteBranches {
				for _, row := range snap.Rows {
					decided = append(decided, row.Values[0].Text)
				}
			}
			if snap.Complete || !slices.Equal(decided, tc.decided) {
				t.Fatalf("complete = %t, complete branches give %v, want %v", snap.Complete, decided, tc.decided)
			}
		})
	}
}

// A repository that cannot be read has no known answer. A root without one has
// no refs.
func TestWatchReportsAFailedRootRead(t *testing.T) {
	f := newWatchReadFixture(t, noReaders, recordrelations.Kinds()...)
	root := f.tools.Source.Roots[0]
	f.tools.Host.RootRecordReaders = func(string, string) *recordrelations.Readers {
		readers := &recordrelations.Readers{}
		gitrelations.NewReader(gitrelations.Config{RootID: root.ID, RootDir: root.Path}).Bind(readers)
		return readers
	}
	sub := f.subscription(t, f.request(f.root, "SELECT 1 WHERE NOT EXISTS (SELECT 1 FROM git_refs)"))
	repository := filepath.Join(root.Path, ".git")
	testutil.FailErr(t, "remove repository", os.RemoveAll(repository))
	testutil.FailErr(t, "point to a missing repository", os.WriteFile(repository, []byte("gitdir: missing\n"), 0o644))
	if snap, err := f.evaluator.Evaluate(t.Context(), f.route, sub); err == nil && snap.Complete {
		t.Fatalf("complete with rows %+v", snap.Rows)
	}
}

// Untrusted rows stay marked through the watch.
func TestWatchRowsKeepTheirTrust(t *testing.T) {
	f := newWatchReadFixture(t, oneRowReaders(true, nil), recordrelations.Kinds()...)
	for _, relation := range subscribableRelations() {
		if len(relation.Untrusted) == 0 {
			continue
		}
		statement := "SELECT " + relation.Untrusted[0] + " FROM " + string(relation.Name)
		snap, err := f.evaluator.Evaluate(t.Context(), f.route, f.subscription(t, f.request(f.operand(relation), statement)))
		testutil.FailErr(t, statement, err)
		if len(snap.Rows) != 1 || !snap.Rows[0].Untrusted {
			t.Errorf("%s: rows %+v, want one untrusted row", statement, snap.Rows)
		}
	}
}

// A result that can change without a revision cannot be watched.
func TestWatchRefusesFunctionsOutsideTheRevisions(t *testing.T) {
	f := newWatchReadFixture(t, oneRowReaders(false, nil), recordrelations.Kinds()...)
	for _, call := range []string{"random()", "hex(randomblob(4))"} {
		if _, refusal := f.admit(t, f.request("$db/records.db", "SELECT "+call+" FROM shared_findings")); refusal == nil {
			t.Errorf("%s was admitted", call)
		}
	}
}

// A snapshot is committed only while every revision and database it read is
// unchanged.
func TestWatchBasisCoversRevisionsAndDatabases(t *testing.T) {
	ctx := t.Context()
	f := newWatchReadFixture(t, oneRowReaders(false, nil), recordrelations.Kinds()...)
	advances := int64(0)
	for _, relation := range subscribableRelations() {
		for _, input := range relation.Watch.RevisionInputs {
			sub := f.subscription(t, f.request(f.operand(relation), "SELECT * FROM "+string(relation.Name)))
			snap, err := f.evaluator.Evaluate(ctx, f.route, sub)
			testutil.FailErr(t, "evaluate", err)
			if ok, err := f.evaluator.ValidateBasis(ctx, f.route, snap); err != nil || !ok {
				t.Fatalf("%s: unchanged basis = %v, %v", relation.Name, ok, err)
			}
			if input.Contract == recordrelations.WatchContractTransactional {
				_, err = f.store.ExecContext(ctx, `INSERT INTO watch_table_revisions (table_name, revision, updated_at) VALUES (?1, 1, '2026-12-24T00:00:00Z') ON CONFLICT (table_name) DO UPDATE SET revision = revision + 1`, input.Table)
				testutil.FailErr(t, "advance "+input.Table, err)
			} else {
				advances++
				f.evaluator.ObservedStoreAdvanced(input.Store, "another session", advances)
				if ok, err := f.evaluator.ValidateBasis(ctx, f.route, snap); err != nil || !ok {
					t.Errorf("%s: basis after another session's %s advanced = %v, %v", relation.Name, input.Store, ok, err)
				}
				f.evaluator.ObservedStoreAdvanced(input.Store, []string{"", f.route.SessionID}[advances%2], advances)
			}
			if ok, err := f.evaluator.ValidateBasis(ctx, f.route, snap); err != nil || ok {
				t.Errorf("%s: basis after %s%s advanced = %v, %v", relation.Name, input.Store, input.Table, ok, err)
			}
		}
	}
	snap, err := f.evaluator.Evaluate(ctx, f.route, f.subscription(t, f.request(f.root, "SELECT * FROM scan_runs")))
	testutil.FailErr(t, "evaluate root", err)
	replaced := maps.Clone(snap.AttachmentIDs)
	for operand := range replaced {
		replaced[operand] += "-replaced"
	}
	snap.AttachmentIDs = replaced
	if ok, err := f.evaluator.ValidateBasis(ctx, f.route, snap); err != nil || ok {
		t.Fatalf("replaced database basis = %v, %v", ok, err)
	}
}

// Every transactional input names a table of the host store. A watch on any
// other name would never wake.
func TestWatchRevisionInputsNameHostTables(t *testing.T) {
	f := newWatchReadFixture(t, noReaders)
	for _, relation := range subscribableRelations() {
		for _, input := range relation.Watch.RevisionInputs {
			switch input.Contract {
			case recordrelations.WatchContractTransactional:
				var name string
				err := f.store.QueryRowContext(t.Context(), `SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?1`, input.Table).Scan(&name)
				if errors.Is(err, sql.ErrNoRows) {
					t.Errorf("%s: host store has no table %s", relation.Name, input.Table)
				} else {
					testutil.FailErr(t, "schema", err)
				}
			case recordrelations.WatchContractObserved:
				if !slices.ContainsFunc(wire.AllEventTopicValues(), func(topic wire.EventTopic) bool { return slices.Contains(observedStoresForEvent(topic), input.Store) }) {
					t.Errorf("%s: no event advances %s", relation.Name, input.Store)
				}
			}
		}
	}
}

// occurrenceCatalog presents one relation as an occurrence relation.
type occurrenceCatalog struct {
	sqlshape.CatalogView
	relation, sequence, epoch string
}

func (c occurrenceCatalog) LookupRelation(schema, name string) (sqlshape.RelationSpec, bool) {
	spec, ok := c.CatalogView.LookupRelation(schema, name)
	if ok && name == c.relation {
		spec.Watchable, spec.Kind, spec.OccurrenceKey, spec.EpochColumn = true, sqlshape.RelationOccurrence, c.sequence, c.epoch
	}
	return spec, ok
}

// An occurrence watermark comes from the same managed read as the rows, and a
// partial read supplies no watermark.
func TestOccurrenceWatermarkComesFromTheManagedRead(t *testing.T) {
	partial := false
	readers := oneRowReaders(false, func() ([]recordrelations.Incomplete, error) {
		if partial {
			return oneGap(), nil
		}
		return nil, nil
	})
	f := newWatchReadFixture(t, readers, recordrelations.Kinds()...)
	f.catalog = occurrenceCatalog{CatalogView: f.catalog, relation: "shared_findings", sequence: "seq"}
	f.evaluator = f.newEvaluator()
	analysis := &sqlshape.Analysis{Mode: sqlshape.ModeOccurrence, ReadRelations: []string{"main.shared_findings"}}
	want := f.managedRows(t, "$db/records.db", "SELECT max(seq) FROM shared_findings")[0][0].Int64
	read := func() (queryengine.OccurrenceWatermark, error) {
		source, err := f.evaluator.OpenWatermark(t.Context(), f.route, f.request("$db/records.db", ""), analysis)
		testutil.FailErr(t, "open watermark", err)
		defer func() { testutil.FailErr(t, "close watermark", source.Close()) }()
		_, mark, err := source.Read(t.Context())
		return mark, err
	}
	mark, err := read()
	testutil.FailErr(t, "read watermark", err)
	if want == 0 || mark.LatestSeq != want || mark.OldestRetainedSeq != want {
		t.Fatalf("watermark = %+v, managed maximum = %d", mark, want)
	}
	partial = true
	if mark, err := read(); !errors.Is(err, queryengine.ErrAuthorityOutage) {
		t.Fatalf("partial watermark = %+v, %v", mark, err)
	}
}

// A backlog of any length is read in pages: first what is still owed, then the
// occurrences after the ones examined, in order and through the statement's own
// condition.
func TestAnOccurrenceBacklogIsReadInPages(t *testing.T) {
	const last = 2*queryengine.OccurrencePageSize + 10
	f := newWatchReadFixture(t, func(rowIdentity) *recordrelations.Readers {
		return &recordrelations.Readers{SharedFindings: func(context.Context, recordrelations.Request) ([]recordrelations.SharedFindingsRow, []recordrelations.Incomplete, error) {
			var rows []recordrelations.SharedFindingsRow
			for seq := int64(last); seq > 0; seq-- {
				rows = append(rows, recordrelations.SharedFindingsRow{FindingId: strconv.FormatInt(seq, 10), Seq: seq, Summary: "s"})
			}
			return rows, nil, nil
		}}
	}, recordrelations.Kinds()...)
	f.catalog = occurrenceCatalog{CatalogView: f.catalog, relation: "shared_findings", sequence: "seq"}
	f.evaluator = f.newEvaluator()
	req := f.request("$db/records.db", "SELECT seq, summary FROM shared_findings WHERE seq <> ?; ")
	req.Mode, req.Params = sqlshape.ModeOccurrence, []sqlshape.ParamValue{sqlshape.IntParam(15)}
	sub := f.subscription(t, req)
	sub.ExaminedThrough = 10
	sub.PendingOccRows = []queryengine.Row{{OccurrenceSeq: 3}}

	want := []int64{3}
	for seq := int64(11); seq <= last; seq++ {
		if seq != 15 {
			want = append(want, seq)
		}
	}
	var got []int64
	for more := true; more; {
		snap, err := f.evaluator.Evaluate(t.Context(), f.route, sub)
		testutil.FailErr(t, "read a page", err)
		// A later occurrence does not take back what this page holds.
		_, err = f.store.ExecContext(t.Context(), `INSERT INTO watch_table_revisions (table_name, revision, updated_at) VALUES ('findings', 1, '2026-12-24T00:00:00Z') ON CONFLICT (table_name) DO UPDATE SET revision = revision + 1`)
		testutil.FailErr(t, "advance the source", err)
		if ok, err := f.evaluator.ValidateBasis(t.Context(), f.route, snap); err != nil || !ok {
			t.Fatalf("basis after a later occurrence = %v, %v", ok, err)
		}
		for _, row := range snap.Rows {
			got = append(got, row.OccurrenceSeq)
		}
		if more = snap.HasMorePages; more {
			sub.ExaminedThrough, sub.PendingOccRows = got[len(got)-1], nil
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("read %d occurrences, want %d in order: %v", len(got), len(want), got)
	}
}

// A wake reads the events after the ones it has examined, and those still owed,
// however many came before. What is left over when the numbering does not go on
// is still found in the whole log.
func TestAWakeReadsOnlyNewEvents(t *testing.T) {
	const examined = 40
	oldest, last, epoch := int64(1), int64(examined+2), "e1"
	var read []int64
	f := newWatchReadFixture(t, func(rowIdentity) *recordrelations.Readers {
		return &recordrelations.Readers{Events: func(_ context.Context, req recordrelations.Request) ([]recordrelations.EventsRow, []recordrelations.Incomplete, error) {
			var rows []recordrelations.EventsRow
			for seq := oldest; seq <= last; seq++ {
				if req.From == nil || seq >= *req.From {
					rows = append(rows, recordrelations.EventsRow{Seq: seq, Epoch: epoch, Kind: "worker_finished"})
					read = append(read, seq)
				}
			}
			return rows, nil, nil
		}}
	}, recordrelations.Kinds()...)
	f.catalog = occurrenceCatalog{CatalogView: f.catalog, relation: "events", sequence: "seq", epoch: "epoch"}
	f.evaluator = f.newEvaluator()
	req := f.request("$db/records.db", "SELECT seq, epoch FROM events WHERE kind = 'worker_finished'")
	req.Mode = sqlshape.ModeOccurrence
	sub := f.subscription(t, req)
	sub.OccurrenceEpoch, sub.ExaminedThrough = epoch, examined
	evaluate := func() queryengine.EvalSnapshot {
		t.Helper()
		read = nil
		snap, err := f.evaluator.Evaluate(t.Context(), f.route, sub)
		testutil.FailErr(t, "evaluate", err)
		return snap
	}
	numbers := func(snap queryengine.EvalSnapshot) (out []int64) {
		for _, row := range snap.Rows {
			out = append(out, row.OccurrenceSeq)
		}
		return out
	}

	snap := evaluate()
	if got := numbers(snap); !slices.Equal(got, []int64{examined + 1, examined + 2}) || snap.LatestOccurrenceSeq != last {
		t.Fatalf("the new events are %v up to %d", got, snap.LatestOccurrenceSeq)
	}
	if least := slices.Min(read); least < examined {
		t.Errorf("event %d was read again", least)
	}
	sub.PendingOccRows = []queryengine.Row{{OccurrenceEpoch: epoch, OccurrenceSeq: examined - 3}}
	if got := numbers(evaluate()); !slices.Equal(got, []int64{examined - 3, examined + 1, examined + 2}) {
		t.Fatalf("with one owed the events are %v", got)
	}
	if least := slices.Min(read); least < examined-3 {
		t.Errorf("event %d was read again with one owed", least)
	}
	sub.PendingOccRows = nil

	oldest = examined + 2
	if snap := evaluate(); snap.OldestRetainedSeq != oldest || snap.LatestOccurrenceSeq != last {
		t.Errorf("after a loss the log reaches from %d to %d", snap.OldestRetainedSeq, snap.LatestOccurrenceSeq)
	}
	oldest, last, epoch = 1, 5, "e2"
	if snap := evaluate(); snap.OccurrenceEpoch != epoch || snap.OldestRetainedSeq != 1 || snap.LatestOccurrenceSeq != last || len(snap.Rows) != 5 {
		t.Errorf("a new numbering reads as %+v", snap)
	}
}
