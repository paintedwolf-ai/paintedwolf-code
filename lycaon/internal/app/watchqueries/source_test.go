package watchqueries

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/gitrelations"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/scope"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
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
type steppedClock struct{ now time.Time }

func (c *steppedClock) Now() time.Time      { return c.now }
func (c *steppedClock) Mono() time.Duration { return time.Duration(c.now.UnixNano()) }

type watchReadFixture struct {
	clock     *steppedClock
	store     *db.Store
	boundary  *sandbox.Boundary
	tools     tools.ToolContext
	root      string // operand of the project root's database
	catalog   sqlshape.CatalogView
	evaluator *evaluator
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

	boundary := boundaryReading(kinds...)
	workspace := scope.New(sessions.Sessions)
	workspace.SetProjects(projects)
	folders := scratch.New(filepath.Join(dir, "scratch"))
	folders.BindNames(sessions.Sessions)
	testutil.FailErr(t, "bind databases", workspace.BindDatabases(ctx, folders, boundary))
	t.Cleanup(func() { _ = workspace.CloseDatabases() })
	frame, err := workspace.DatabaseFrame(ctx, sess, "coordinator")
	testutil.FailErr(t, "open database frame", err)
	if frame == nil {
		t.Fatal("no managed database frame")
	}

	f := &watchReadFixture{
		store: store, boundary: boundary, catalog: newWatchCatalog(), clock: &steppedClock{now: time.Date(2026, 3, 6, 12, 0, 0, 0, time.UTC)},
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
	f.tools.Host.ChildWorkerSessions = map[string]string{"w": sess.ID}
	readers := bind(rowIdentity{"SessionId": sess.ID, "RootId": f.tools.Source.ActiveRootID, "WorkerId": ""})
	f.tools.Host.Databases = frame
	f.tools.Host.SessionScratchDir = filepath.Join(dir, "scratch")
	f.tools.Host.RecordReaders = readers
	f.tools.Host.RootRecordReaders = func(string, string) *recordrelations.Readers { return readers }
	f.evaluator = f.newEvaluator()
	return f
}

func everyRecordKind() []recordrelations.Kind {
	return slices.Sorted(maps.Keys(recordrelations.AllKinds()))
}

// boundaryReading lets the coordinator read records of these kinds.
func boundaryReading(kinds ...recordrelations.Kind) *sandbox.Boundary {
	return sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{
		ID: "coordinator", Tools: map[string]bool{"command": true}, CommandEffects: toolcontract.AllCommandEffects(), Records: kinds,
	}})
}

func (f *watchReadFixture) newEvaluator() *evaluator {
	return newEvaluator(evaluatorConfig{
		hostDB: f.store, catalog: f.catalog, clock: f.clock,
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
	rows, _ := f.managedRead(t, database, statement)
	return rows
}

func (f *watchReadFixture) managedRead(t *testing.T, database, statement string) ([][]sqlshape.ParamValue, []recordrelations.CoverageEntry) {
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
			return out, cursor.Coverage()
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

// A generated calendar reads minutes in a requested interval. The calendar
// tests exercise those observations with a clock instead of a stored row.
func snapshotRelations() []recordrelations.Relation {
	return slices.DeleteFunc(subscribableRelations(), func(rel recordrelations.Relation) bool {
		return slices.ContainsFunc(rel.Watch.RevisionInputs, func(in recordrelations.WatchRevisionInput) bool { return in.Generated })
	})
}

// Include every declared kind so a write to any contributing table is visible.
func (f *watchReadFixture) rowsOf(rel recordrelations.Relation, projection string) string {
	stmt := "SELECT " + projection + " FROM " + string(rel.Name)
	spec, _ := f.catalog.LookupRelation("main", string(rel.Name))
	if spec.QuestionRelation {
		var kinds []string
		for _, kind := range slices.Sorted(maps.Keys(spec.Kinds)) {
			kinds = append(kinds, sqlshape.FormatSQLLiteral(sqlshape.TextParam(kind)))
		}
		stmt += " WHERE kind IN (" + strings.Join(kinds, ",") + ")"
	}
	return stmt
}

// rowIdentity holds, by row field, the values that make a row the session's own.
type rowIdentity map[string]string

func noReaders(rowIdentity) *recordrelations.Readers { return &recordrelations.Readers{} }

// oneRowReaders binds every record reader to one generated row of the session,
// optionally with a gap or a failure of each read.
func oneRowReaders(untrusted bool, during func(context.Context) ([]recordrelations.Incomplete, error)) func(rowIdentity) *recordrelations.Readers {
	return func(identity rowIdentity) *recordrelations.Readers {
		readers := &recordrelations.Readers{}
		fields := reflect.ValueOf(readers).Elem()
		for i := range fields.NumField() {
			field := fields.Field(i)
			if field.Kind() != reflect.Func || !field.CanSet() {
				continue
			}
			values := closedValues(identity, fields.Type().Field(i).Name)
			result := field.Type().Out(0)
			if result.Kind() != reflect.Slice {
				continue
			}
			field.Set(reflect.MakeFunc(field.Type(), func(args []reflect.Value) []reflect.Value {
				var gaps []recordrelations.Incomplete
				var err error
				if during != nil {
					gaps, err = during(args[0].Interface().(context.Context))
				}
				rows := reflect.MakeSlice(result, 1, 1)
				fillRow(rows.Index(0), values, untrusted)
				switch r := rows.Index(0).Addr().Interface().(type) {
				case *recordrelations.TasksRow:
					r.Kind = "worker"
				case *recordrelations.EventsRow:
					r.Kind = "worker_finished"
				case *recordrelations.RequirementsRow:
					r.Kind = "workers_idle"
				}
				return []reflect.Value{rows, reflect.ValueOf(gaps), reflect.ValueOf(&err).Elem()}
			}))
		}
		return readers
	}
}

// closedValues adds to the identity, for each column of a relation that takes
// only listed values, the first of these.
func closedValues(identity rowIdentity, relation string) rowIdentity {
	root, err := schema.Objects()
	records, recordsErr := schema.Records()
	if err = errors.Join(err, recordsErr); err != nil {
		panic(err)
	}
	values := maps.Clone(identity)
	for _, object := range slices.Concat(root, records) {
		if rowField(object.Name) != relation {
			continue
		}
		for _, column := range object.Columns {
			if len(column.Allowed) != 0 {
				values[rowField(column.Name)] = column.Allowed[0]
			}
		}
	}
	return values
}

// rowField is the Go name of a relation or column.
func rowField(name string) string {
	var out strings.Builder
	for part := range strings.SplitSeq(name, "_") {
		out.WriteString(strings.ToUpper(part[:1]) + part[1:])
	}
	return out.String()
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
	f := newWatchReadFixture(t, oneRowReaders(false, nil), everyRecordKind()...)
	for _, relation := range snapshotRelations() {
		t.Run(string(relation.Name), func(t *testing.T) {
			database, statement := f.operand(relation), f.rowsOf(relation, "*")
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
	f := newWatchReadFixture(t, noReaders, everyRecordKind()...)
	for _, relation := range subscribableRelations() {
		if _, builtin := map[recordrelations.Name]bool{"git_refs": true, "git_status": true}[relation.Name]; builtin {
			continue
		}
		_, refusal := f.admit(t, f.request(f.operand(relation), "SELECT * FROM "+string(relation.Name)))
		if refusal == nil || refusal.Reason != sqlshape.RefusalRecordsUnavailable {
			t.Errorf("%s: refusal = %+v, want unavailable", relation.Name, refusal)
		}
	}
}

// A profile's records reach limits its watches exactly as it limits queries.
func TestWatchKeepsRecordKindsWithheld(t *testing.T) {
	for _, relation := range subscribableRelations() {
		kinds := slices.DeleteFunc(everyRecordKind(), func(kind recordrelations.Kind) bool { return kind == relation.Kind })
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
	for name, during := range map[string]func(context.Context) ([]recordrelations.Incomplete, error){
		"failed":  func(context.Context) ([]recordrelations.Incomplete, error) { return nil, failure },
		"partial": func(context.Context) ([]recordrelations.Incomplete, error) { return oneGap(), nil },
	} {
		f := newWatchReadFixture(t, oneRowReaders(false, during), everyRecordKind()...)
		for _, relation := range snapshotRelations() {
			if relation.Name == "git_refs" || relation.Name == "git_status" {
				continue
			}
			t.Run(name+"/"+string(relation.Name), func(t *testing.T) {
				statement := f.rowsOf(relation, "count(*)")
				if name == "failed" {
					statement = f.rowsOf(relation, "*")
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
		readers.ScanFindings = oneRowReaders(false, func(context.Context) ([]recordrelations.Incomplete, error) { return oneGap(), nil })(identity).ScanFindings
		return readers
	}, everyRecordKind()...)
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
			if snap.RowsHold {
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
	f := newWatchReadFixture(t, noReaders, everyRecordKind()...)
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
	f := newWatchReadFixture(t, oneRowReaders(true, nil), everyRecordKind()...)
	for _, relation := range snapshotRelations() {
		if len(relation.Untrusted) == 0 {
			continue
		}
		statement := f.rowsOf(relation, relation.Untrusted[0])
		snap, err := f.evaluator.Evaluate(t.Context(), f.route, f.subscription(t, f.request(f.operand(relation), statement)))
		testutil.FailErr(t, statement, err)
		if len(snap.Rows) != 1 || !snap.Rows[0].Untrusted {
			t.Errorf("%s: rows %+v, want one untrusted row", statement, snap.Rows)
		}
	}
}

// A result that can change without a revision cannot be watched.
func TestWatchRefusesFunctionsOutsideTheRevisions(t *testing.T) {
	f := newWatchReadFixture(t, oneRowReaders(false, nil), everyRecordKind()...)
	for _, call := range []string{"random()", "hex(randomblob(4))", "changes()", "date('now')"} {
		for _, statement := range []string{
			"SELECT %s FROM shared_findings",
			"WITH f AS (SELECT * FROM shared_findings) SELECT 1 FROM f WHERE %s > 0",
			"SELECT count(*) OVER (ORDER BY %s) FROM shared_findings",
			"SELECT 1 FROM shared_findings WHERE 1 IN (SELECT %s FROM shared_findings)",
			"SELECT count(*) FROM (shared_findings f JOIN shared_findings g ON %s > 0)",
		} {
			statement = fmt.Sprintf(statement, call)
			if _, refusal := f.admit(t, f.request("$db/records.db", statement)); refusal == nil {
				t.Errorf("%s was admitted", statement)
			}
		}
	}
}

// A read of host tables alone stays true after a later commit. One that also
// observes another store does not, and neither does one of a replaced database.
func TestWatchBasisCoversRevisionsAndDatabases(t *testing.T) {
	ctx := t.Context()
	f := newWatchReadFixture(t, oneRowReaders(false, nil), everyRecordKind()...)
	advances := int64(0)
	for _, relation := range snapshotRelations() {
		sub := f.subscription(t, f.request(f.operand(relation), f.rowsOf(relation, "*")))
		observed := slices.ContainsFunc(sub.Analysis.RevisionInputs, func(in sqlshape.RevisionInput) bool { return in.Contract == sqlshape.ContractObserved })
		for _, input := range sub.Analysis.RevisionInputs {
			if input.Contract == sqlshape.ContractClock {
				continue
			}
			snap, err := f.evaluator.Evaluate(ctx, f.route, sub)
			testutil.FailErr(t, "evaluate", err)
			if ok, err := f.evaluator.ValidateBasis(ctx, f.route, snap); err != nil || !ok {
				t.Fatalf("%s: unchanged basis = %v, %v", relation.Name, ok, err)
			}
			if input.Contract == sqlshape.ContractTransactional {
				_, err = f.store.ExecContext(ctx, `INSERT INTO watch_table_revisions (table_name, revision) VALUES (?1, 1) ON CONFLICT (table_name) DO UPDATE SET revision = revision + 1`, input.Table)
				testutil.FailErr(t, "advance "+input.Table, err)
			} else {
				advances++
				f.evaluator.ObservedStoreAdvanced(observedStore{store: input.Store, session: "another session"}, advances)
				if ok, err := f.evaluator.ValidateBasis(ctx, f.route, snap); err != nil || !ok {
					t.Errorf("%s: basis after another session's %s advanced = %v, %v", relation.Name, input.Store, ok, err)
				}
				f.evaluator.ObservedStoreAdvanced(observedStore{store: input.Store, session: []string{"", f.route.SessionID}[advances%2]}, advances)
			}
			if ok, err := f.evaluator.ValidateBasis(ctx, f.route, snap); err != nil || ok == observed {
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

// What is written while a look goes on cannot spoil one that reads only the
// host's records, which come from one state. It shows as a later revision, for
// which another look is owed. A look at any other source is thrown away.
func TestAWriteDuringALook(t *testing.T) {
	var f *watchReadFixture
	var write func(context.Context) error
	f = newWatchReadFixture(t, oneRowReaders(false, func(ctx context.Context) ([]recordrelations.Incomplete, error) {
		return nil, write(ctx)
	}), everyRecordKind()...)
	advances := int64(0)
	for _, relation := range snapshotRelations() {
		if relation.Name == recordrelations.GitRefs || relation.Name == recordrelations.GitStatus {
			continue // the fixture reads these from the repository
		}
		t.Run(string(relation.Name), func(t *testing.T) {
			sub := f.subscription(t, f.request(f.operand(relation), f.rowsOf(relation, "*")))
			inputs := slices.DeleteFunc(slices.Clone(sub.Analysis.RevisionInputs), func(in sqlshape.RevisionInput) bool { return in.Contract == sqlshape.ContractClock })
			stands := !slices.ContainsFunc(inputs, func(in sqlshape.RevisionInput) bool { return in.Contract == sqlshape.ContractObserved })
			written := 0
			write = func(ctx context.Context) error {
				written++
				for _, input := range inputs {
					if input.Contract.InMemory() {
						advances++
						f.evaluator.ObservedStoreAdvanced(observedStore{store: input.Store, session: f.route.SessionID}, advances)
						continue
					}
					if _, err := f.store.ExecContext(t.Context(), `INSERT INTO watch_table_revisions (table_name, revision) VALUES (?1, 1) ON CONFLICT (table_name) DO UPDATE SET revision = revision + 1`, input.Table); err != nil {
						return fmt.Errorf("advance %s: %w", input.Table, err)
					}
				}
				return nil
			}
			look := func() queryengine.EvalSnapshot {
				t.Helper()
				snap, err := f.evaluator.Evaluate(t.Context(), f.route, sub)
				testutil.FailErr(t, "evaluate", err)
				return snap
			}
			during := look()
			if written == 0 {
				t.Fatal("nothing was written during the look")
			}
			if valid, err := f.evaluator.ValidateBasis(t.Context(), f.route, during); err != nil || valid != stands {
				t.Fatalf("the look holds = %t, %v, want %t", valid, err, stands)
			}
			write = func(context.Context) error { return nil }
			if later := look(); later.Position.MovedSince(during.Position) != (len(inputs) > 0) {
				t.Fatalf("the write does not show: %+v, then %+v", during.Position, later.Position)
			}
		})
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
				// Named files are followed one by one, and endpoint probes
				// announce themselves directly, without events.
				if input.Store != namedFilesStore && input.Store != endpointStore && !slices.ContainsFunc(wire.AllEventTopicValues(), func(topic wire.EventTopic) bool {
					return slices.Contains(observedStoresForEvent(wire.EventEnvelope{Topic: topic}), input.Store)
				}) {
					t.Errorf("%s: no event advances %s", relation.Name, input.Store)
				}
			}
		}
	}
}

// keptEvents is a log of events that holds the numbers from oldest to latest,
// and records which of them were read.
type keptEvents struct {
	epoch          string
	oldest, latest int64
	read           []int64
	unknown        error // why the bounds cannot be read
}

func (k *keptEvents) bind(rowIdentity) *recordrelations.Readers {
	return &recordrelations.Readers{
		Events: func(_ context.Context, req recordrelations.Request) ([]recordrelations.EventsRow, []recordrelations.Incomplete, error) {
			var rows []recordrelations.EventsRow
			for seq := k.oldest; seq <= k.latest; seq++ {
				if seq > req.Above["seq"] {
					rows = append(rows, recordrelations.EventsRow{Seq: seq, Epoch: k.epoch, Kind: "worker_finished"})
					k.read = append(k.read, seq)
				}
			}
			return rows, nil, nil
		},
		EventsBounds: func(context.Context) (recordrelations.Bounds, error) {
			return recordrelations.Bounds{Epoch: k.epoch, Oldest: k.oldest, Latest: k.latest}, k.unknown
		},
	}
}

func occurrenceNumbers(snap queryengine.EvalSnapshot) (out []int64) {
	for _, row := range snap.Rows {
		out = append(out, row.OccurrenceSeq)
	}
	return out
}

// A bound that cannot be read is an outage, at registration and at every look:
// neither an empty log nor a loss.
func TestABoundThatCannotBeReadIsNotKnown(t *testing.T) {
	log := &keptEvents{epoch: "e1", oldest: 1, latest: 3}
	f := newWatchReadFixture(t, log.bind, everyRecordKind()...)
	req := f.request("$db/records.db", "SELECT seq, epoch FROM events WHERE kind = 'worker_finished'")
	req.Mode = sqlshape.ModeOccurrence
	sub := f.subscription(t, req)
	for _, unknown := range []error{nil, errors.New("the log does not answer")} {
		log.unknown = unknown
		source, err := f.evaluator.OpenWatermark(t.Context(), f.route, req, sub.Analysis)
		testutil.FailErr(t, "open watermark", err)
		_, mark, err := source.Read(t.Context())
		testutil.FailErr(t, "close watermark", source.Close())
		_, look := f.evaluator.Evaluate(t.Context(), f.route, sub)
		if known := unknown == nil; errors.Is(err, queryengine.ErrAuthorityOutage) == known || errors.Is(look, queryengine.ErrAuthorityOutage) == known {
			t.Errorf("log error %v: the registration has %+v, %v and a look %v", unknown, mark, err, look)
		}
	}
}

// A backlog of any length is read in pages: first what is still owed, then the
// occurrences after the ones examined, in order and through the statement's own
// condition.
func TestAnOccurrenceBacklogIsReadInPages(t *testing.T) {
	const last = 2*queryengine.OccurrencePageSize + 10
	f := newWatchReadFixture(t, (&keptEvents{epoch: "e1", oldest: 1, latest: last}).bind, everyRecordKind()...)
	req := f.request("$db/records.db", "SELECT seq, epoch FROM events WHERE kind = 'worker_finished' AND seq <> ?; ")
	req.Mode, req.Params = sqlshape.ModeOccurrence, []sqlshape.ParamValue{sqlshape.IntParam(15)}
	sub := f.subscription(t, req)
	sub.Occurrences.Epoch, sub.Occurrences.ExaminedThrough = "e1", 10
	sub.Occurrences.Owed = []queryengine.Row{{OccurrenceEpoch: "e1", OccurrenceSeq: 3}}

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
		_, err = f.store.ExecContext(t.Context(), `INSERT INTO watch_table_revisions (table_name, revision) VALUES ('event_log', 1) ON CONFLICT (table_name) DO UPDATE SET revision = revision + 1`)
		testutil.FailErr(t, "advance the source", err)
		if ok, err := f.evaluator.ValidateBasis(t.Context(), f.route, snap); err != nil || !ok {
			t.Fatalf("basis after a later occurrence = %v, %v", ok, err)
		}
		got = append(got, occurrenceNumbers(snap)...)
		if more = snap.HasMorePages; more {
			sub.Occurrences.ExaminedThrough, sub.Occurrences.Owed = got[len(got)-1], nil
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("read %d occurrences, want %d in order: %v", len(got), len(want), got)
	}
}

// A wake reads the events after the ones it has examined, and those still owed,
// however many came before. A new numbering is read from its beginning.
func TestAWakeReadsOnlyNewEvents(t *testing.T) {
	const examined = 40
	log := &keptEvents{epoch: "e1", oldest: 1, latest: examined + 2}
	f := newWatchReadFixture(t, log.bind, everyRecordKind()...)
	req := f.request("$db/records.db", "SELECT seq, epoch FROM events WHERE kind = 'worker_finished'")
	req.Mode = sqlshape.ModeOccurrence
	sub := f.subscription(t, req)
	sub.Occurrences.Epoch, sub.Occurrences.ExaminedThrough = "e1", examined
	for _, step := range []struct {
		name string
		log  keptEvents
		owed []queryengine.Row
		want []int64
	}{
		{"two new", keptEvents{epoch: "e1", oldest: 1, latest: examined + 2}, nil, []int64{examined + 1, examined + 2}},
		{"one owed", keptEvents{epoch: "e1", oldest: 1, latest: examined + 2}, []queryengine.Row{{OccurrenceEpoch: "e1", OccurrenceSeq: examined - 3}}, []int64{examined - 3, examined + 1, examined + 2}},
		{"one new is gone", keptEvents{epoch: "e1", oldest: examined + 2, latest: examined + 2}, nil, []int64{examined + 2}},
		{"numbered anew", keptEvents{epoch: "e2", oldest: 1, latest: 5}, nil, []int64{1, 2, 3, 4, 5}},
	} {
		*log, sub.Occurrences.Owed = step.log, step.owed
		snap, err := f.evaluator.Evaluate(t.Context(), f.route, sub)
		testutil.FailErr(t, step.name, err)
		if got := occurrenceNumbers(snap); !slices.Equal(got, step.want) || snap.OccurrenceEpoch != step.log.epoch ||
			snap.OldestRetainedSeq != step.log.oldest || snap.LatestOccurrenceSeq != step.log.latest {
			t.Errorf("%s: events %v of %+v, want %v", step.name, got, snap, step.want)
		}
		for _, seq := range log.read {
			if seq < step.want[0] {
				t.Errorf("%s: event %d was read again", step.name, seq)
			}
		}
	}
}

func TestWatchKeySeparatesRoundMessagesAndRejectsDuplicateRows(t *testing.T) {
	rows := []recordrelations.WorkerRoundsRow{
		{WorkerId: "w", Round: new(int64(1)), Seq: new(int64(1))},
		{WorkerId: "w", Round: new(int64(1)), Seq: new(int64(2))},
		{WorkerId: "w", Round: new(int64(2))},
		{WorkerId: "w", Round: new(int64(3))},
	}
	f := newWatchReadFixture(t, func(rowIdentity) *recordrelations.Readers {
		return &recordrelations.Readers{WorkerRounds: func(context.Context, recordrelations.Request) ([]recordrelations.WorkerRoundsRow, []recordrelations.Incomplete, error) {
			return rows, nil, nil
		}}
	}, everyRecordKind()...)
	engine := queryengine.NewEngine(queryengine.Config{
		Clock: f.clock, Catalog: f.catalog, Evaluator: f.evaluator, KeyProvider: &watchKeys{directory: t.TempDir()},
	})
	req := sqlshape.AnalyzeRequest{
		Database: "$db/records.db", Mode: sqlshape.ModeChange, On: []sqlshape.Transition{sqlshape.TransitionUpdated},
		SQL: "SELECT worker_id, round, seq, settled FROM worker_rounds", Keys: []string{"worker_id", "round", "seq"},
	}
	view, err := engine.Preview(t.Context(), f.route, req)
	testutil.FailErr(t, "preview worker history", err)
	if !view.Admitted || view.KeyCount != len(rows) {
		t.Fatalf("worker history preview %+v", view)
	}
	rows = append(rows, recordrelations.WorkerRoundsRow{WorkerId: "w", Round: new(int64(1)), Seq: new(int64(2)), Settled: new(int64(1))})
	view, err = engine.Preview(t.Context(), f.route, req)
	testutil.FailErr(t, "preview duplicate worker message", err)
	_, refusal, err := engine.Register(t.Context(), queryengine.RegisterInput{Request: req, Route: f.route, WatchID: "rounds", Handle: "w_rounds"})
	testutil.FailErr(t, "register duplicate worker message", err)
	if view.Refusal == nil || view.Refusal.Reason != sqlshape.RefusalTransitionKey || refusal == nil || refusal.Reason != view.Refusal.Reason {
		t.Fatalf("duplicate key preview %+v, registration %v", view, refusal)
	}
}

func TestReadinessWithoutAReaderCannotSatisfyAnAbsence(t *testing.T) {
	f := newWatchReadFixture(t, noReaders, everyRecordKind()...)
	e := queryengine.NewEngine(queryengine.Config{Clock: f.clock, Catalog: f.catalog, Evaluator: f.evaluator})
	req := f.request("$db/records.db", "SELECT 1 WHERE NOT EXISTS (SELECT 1 FROM endpoint_readiness WHERE target = ? AND ready = 0)")
	req.Params = []sqlshape.ParamValue{sqlshape.TextParam("http://localhost:8010/")}
	preview, err := e.Preview(t.Context(), f.route, req)
	testutil.FailErr(t, "preview", err)
	if preview.Admitted || preview.Refusal == nil || preview.Refusal.Reason != sqlshape.RefusalRecordsUnavailable {
		t.Fatalf("preview without a reader: %+v", preview)
	}
	in := queryengine.RegisterInput{Route: f.route, WatchID: "service", Handle: "w_service", Request: req}
	result, refusal, err := e.Register(t.Context(), in)
	testutil.FailErr(t, "register", err)
	if refusal == nil || refusal.Reason != sqlshape.RefusalRecordsUnavailable || len(result.Fires) != 0 || e.Live(in.WatchID) {
		t.Fatalf("registration without a reader: %+v, refusal %+v", result, refusal)
	}
	f.tools.Host.RecordReaders.EndpointReadiness = func(context.Context, recordrelations.Request) ([]recordrelations.EndpointReadinessRow, []recordrelations.Incomplete, error) {
		return nil, nil, nil
	}
	preview, err = e.Preview(t.Context(), f.route, req)
	testutil.FailErr(t, "preview with an empty reader", err)
	if !preview.Admitted || preview.HoldsNow == nil || !*preview.HoldsNow || !preview.Complete {
		t.Fatalf("preview with no rows from the reader: %+v", preview)
	}
}
