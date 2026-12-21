package toolhost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/lycaon/lycaon/pkg/api"
	ts "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

type databaseRegistry struct{ workspace.Inventory }

func (r *databaseRegistry) WithInventory(_ context.Context, fn func(workspace.Inventory) error) error {
	return fn(r.Inventory)
}

func TestComposedSessionSQLite(t *testing.T) {
	f := newComposedProgramFixture(t)
	ctx := t.Context()
	reg := &databaseRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: f.Session, Actor: "agent"}, Roots: []workspace.Root{{ID: "r1", Label: "root", Variable: "root", Authority: "one", Visible: true}}}}
	private := filepath.Join(t.TempDir(), "databases", "session")
	testutil.FailErr(t, "prepare", os.MkdirAll(private, 0700))
	d := workspace.NewDirectory(private, nil)
	defer d.Close()
	area, err := d.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "capture", err)
	var spawned atomic.Int32
	f.Configure = func(tc *tools.ToolContext) {
		tc.Host.Databases = area
		tc.Source.RecordViewProcess = func(int) error { spawned.Add(1); return nil }
	}
	for _, candidate := range []string{"empty", "unrelated"} {
		t.Run(candidate, func(t *testing.T) {
			path := ""
			if candidate == "unrelated" {
				path = t.TempDir()
				name := "sqlite3"
				if runtime.GOOS == "windows" {
					name += ".exe"
				}
				testutil.FailErr(t, "competing executable", os.WriteFile(filepath.Join(path, name), []byte("not a database client"), 0700))
			}
			t.Setenv("PATH", path)
			if _, err := exec.LookPath("sqlite3"); (err == nil) != (path != "") {
				t.Fatalf("ambiguous PATH control: %v", err)
			}
			got := callComposedProgram(t, f, `sqlite3 -readonly "$db/root.db" 'SELECT 8*7' | cat`)
			if got.Status != 0 || got.Stdout != "56\n" || got.NativeGaps != 0 || got.ExecutedChildren != 2 || spawned.Load() != 0 {
				t.Fatalf("dispatch %+v launches=%d", got, spawned.Load())
			}
			t.Logf("path=%s program=%s status=%d children=%d gaps=%d launches=%d", candidate, got.ProgramID, got.Status, got.ExecutedChildren, got.NativeGaps, spawned.Load())
		})
	}
	ordinary := filepath.Join(f.Dir, "root.db")
	db, err := sql.Open("sqlite", ordinary)
	testutil.FailErr(t, "open project database", err)
	_, err = db.ExecContext(ctx, "CREATE TABLE ordinary(marker TEXT); INSERT INTO ordinary VALUES ('external-731')")
	testutil.FailErr(t, "seed project database", err)
	testutil.FailErr(t, "close project database", db.Close())
	original, err := os.ReadFile(ordinary)
	testutil.FailErr(t, "before image", err)
	for _, tc := range []struct{ script, want string }{
		{`ls "$db"`, "records.db\nroot.db\n"},
		{`ls "$db"/*.db`, filepath.FromSlash("/@db/records.db") + "\n" + filepath.FromSlash("/@db/root.db") + "\n"},
		{`stat -c '%s' "$db/root.db"`, "0\n"},
		{`cd "$db" && sqlite3 -readonly root.db 'select 19'`, "19\n"},
		{`sqlite3 -readonly @db/root.db 'select 31'`, "31\n"},
		{`sqlite3 -readonly "$db/root.db" "select 41+1"`, "42\n"},
		{`printf 'select 11;\n' | sqlite3 -readonly "$db/root.db" | cat`, "11\n"},
		{`sqlite3 -readonly "$db"/ro*.db 'select 13'`, "13\n"},
		{`sqlite3 -readonly "$db/root.db" 'select 17' && sqlite3 -readonly @db/root.db 'select 18'`, "17\n18\n"},
		{`sqlite3 -readonly "$db/root.db" <<'SQL'
select 17;
SQL
`, "17\n"},
		{`printf '%s\n' "$(sqlite3 -readonly "$db/root.db" 'select 23')"`, "23\n"},
	} {
		raw, err := f.Call(t, ctx, tc.script)
		if err != nil {
			t.Fatalf("script %q: %v (%s)", tc.script, err, raw)
		}
		var outcome command.ProgramOutcome
		testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &outcome))
		if outcome.Status != 0 || outcome.Stdout != tc.want {
			t.Fatalf("%q: %+v", tc.script, outcome)
		}
	}
	for _, group := range []struct {
		code    string
		scripts []string
	}{
		{"COMMAND_DATABASE_STOPPED", []string{
			`sqlite3 -readonly "file:$db/root.db?mode=ro" 'select 5'`,
			`sqlite3 -readonly "file:%2F%40db%2Froot.db?mode=ro" 'select 5'`,
			`sqlite3 -readonly "file://localhost/@db/root.db" 'select 5'`,
			`sqlite3 -readonly "$db/../root.db" 'select 5'`,
			`sqlite3 -readonly "$db/root.db-wal" 'select 5'`,
			`sqlite3 -readonly "` + filepath.Join(private, "bindings.sqlite") + `" '.tables'`,
			`sqlite3 -readonly "` + filepath.Join(filepath.Dir(private), "other", "private.db") + `" '.schema'`,
		}},
		{"COMMAND_OPTION_UNSUPPORTED", []string{
			`sqlite3 --unknown "$db/root.db"`,
		}},
		{"COMMAND_OPERAND_INVALID", []string{
			`cat "$db/root.db"`,
			`printf fail > "$db/root.db"`,
			`sqlite3 -readonly "$db/root.db" 'select 3' >> "$db/root.db"`,
			`cat "$db/root.db-journal"`,
			`cp "$db/root.db" copied.db`,
			`cp ./root.db "$db/root.db"`,
			`mv "$db" renamed`,
			`mv ./root.db "$db/root.db"`,
			`ln -s ./root.db "$db/symlink"`,
			`ln ./root.db "$db/hardlink"`,
			`ln -sr "$db/root.db" relative-link`,
			`rm "$db/root.db"`,
			`mkdir "$db/unknown"`,
			`touch "$db/root.db-shm"`,
			`printf content > "$db/unknown.db"`,
			`sed -i 's/a/b/g' "$db/root.db"`,
		}},
		{"COMMAND_NATIVE_FORM_UNSUPPORTED", []string{
			`ln ./root.db ./ordinary-hardlink`,
		}},
	} {
		for _, source := range group.scripts {
			raw, err := f.Call(t, ctx, source)
			requireDatabasePathRefusal(t, source, raw, err, group.code)
			if spawned.Load() != 0 {
				t.Fatal("protected operand launched a process")
			}
			if seen := f.Executions(t)["command"]; seen != "" {
				t.Fatalf("protected path reached external dispatch %s %s", source, seen)
			}
		}
	}
	entries, err := os.ReadDir(private)
	if err != nil || len(entries) != 0 {
		t.Fatal("protected namespace changed", entries, err)
	}
	for _, name := range []string{"copied.db", "ordinary-hardlink", "relative-link"} {
		if _, err = os.Lstat(filepath.Join(f.Dir, name)); !os.IsNotExist(err) {
			t.Fatalf("refused operation published %s: %v", name, err)
		}
	}
	var launches int
	testutil.FailErr(t, "managed isolation", f.Database.QueryRowContext(ctx, `SELECT count(*) FROM invocation_program_executions WHERE operation_id='command' OR native_gap_json != ''`).Scan(&launches))
	if launches != 0 {
		t.Fatal("managed invocation reached a device gap", launches)
	}
	checkOrdinarySQLiteOwner(t, f, ordinary, original)
}

// Compare one actual project database with and without the virtual folder.
// The host process owner and file bytes must be identical on both paths.
func checkOrdinarySQLiteOwner(t *testing.T, f *programtest.Fixture, ordinary string, original []byte) {
	t.Helper()
	ctx := t.Context()
	var launches int
	before := f.Executions(t)["sqlite3"]
	const query = `sqlite3 -readonly ./root.db 'SELECT marker FROM ordinary'`
	invoke := func() (int, string, bool) {
		t.Helper()
		raw, err := f.Call(t, ctx, query)
		var result command.ProgramOutcome
		if err == nil {
			testutil.FailErr(t, "ordinary outcome", json.Unmarshal([]byte(raw), &result))
			if result.Status == 0 && result.Stdout != "external-731\n" {
				t.Fatalf("wrong SQLite result %+v", result)
			}
		}
		return result.Status, result.Stdout, err != nil
	}
	status, stdout, refused := invoke()
	f.Configure = nil
	baseStatus, baseOut, baseRefused := invoke()
	if status != baseStatus || stdout != baseOut || refused != baseRefused {
		t.Fatal("ordinary command deviated from unregistered control")
	}
	t.Logf("ordinary sqlite3 control status=%d refused=%v", status, refused)
	if executions := f.Executions(t); executions["sqlite3"] != before || executions["command"] == "" {
		t.Fatalf("ordinary path changed owner %v", executions)
	}
	testutil.FailErr(t, "ordinary receipt", f.Database.QueryRowContext(ctx, `SELECT count(*) FROM invocation_program_executions WHERE operation_id='command' AND native_command='external' AND native_gap_json=''`).Scan(&launches))
	if launches != 2 {
		t.Fatal("ordinary database did not retain the external tool owner", launches)
	}
	data, err := os.ReadFile(ordinary)
	if err != nil || !bytes.Equal(data, original) {
		t.Fatal("ordinary database changed", err)
	}
	t.Logf("project=root.db owner=external executions=%d stdout=%q before=%x after=%x", launches, stdout, sha256.Sum256(original), sha256.Sum256(data))
}

type databaseCohortView struct {
	id  graph.Identity
	src []byte
}

func (v databaseCohortView) Identity() graph.Identity { return v.id }
func (v databaseCohortView) Files(context.Context) ([]graph.File, error) {
	return []graph.File{{Path: "sample.go", Lang: "go", Size: int64(len(v.src)), Digest: fmt.Sprintf("%x", sha256.Sum256(v.src))}}, nil
}
func (v databaseCohortView) Read(context.Context, graph.File) ([]byte, error) { return v.src, nil }
func (v databaseCohortView) Validate(ctx context.Context) error               { return ctx.Err() }

// A cold command, tag lookup and CT navigation capture must all consume one
// live tree. Vary the first acquirer; sharing definitions alone isn't enough.
func TestDatabaseAnalysisCohort(t *testing.T) {
	for _, leader := range []string{"sql", "structure", "tags"} {
		t.Run(leader, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				frame, dir, parser, cache, budget, src := cohortFixture(t)
				entry := frame.Entries()[0]
				id := graph.Identity{RootID: entry.Key, Label: "sample", SnapshotID: "rev", Visibility: "view"}
				release := make(chan struct{})
				var parses atomic.Int32
				parent := tsparse.WithParseObserver(ctx, func(*ts.Language, []byte) { parses.Add(1); <-release })
				attach := databaseAnalysis(parent, parser, frame)
				broker, err := frame.StoredBroker(dir, false, func(_ context.Context, key, _ string) (relation.Source, io.Closer, error) {
					leaseID := id
					leaseID.RootID = key
					source := graph.NewScopedSource(cache, databaseCohortView{leaseID, src}, parser, budget, attach)
					return source, source, nil
				})
				testutil.FailErr(t, "broker", err)
				acquire := func(e workspace.Entry) context.Context {
					lease, err := broker.Open(ctx, filepath.Join(dir, e.Name), true)
					testutil.FailErr(t, "open reader", err)
					t.Cleanup(func() { testutil.FailErr(t, "close reader", lease.Close()) })
					testutil.FailErr(t, "authorize reader", lease.Validate(ctx))
					caller := id
					caller.RootID = lease.RootID
					shared, err := attach(ctx, caller)
					testutil.FailErr(t, "join reader", err)
					return shared
				}
				structureContext := acquire(entry)
				tagContext := acquire(entry)
				peerContext := acquire(frame.Entries()[1])
				for _, changed := range []string{"root", "revision", "visibility"} {
					other := id
					switch changed {
					case "root":
						other.RootID += "2"
					case "revision":
						other.SnapshotID += "2"
					case "visibility":
						other.Visibility += "2"
					}
					if _, err := attach(ctx, other); err == nil {
						t.Fatalf("accepted changed %s", changed)
					}
				}
				var output bytes.Buffer
				var result shell.Result
				var sqlErr, tagErr, structureErr, peerErr error
				var structure repomap.FileTagOutcome
				goEntry := grammars.DetectLanguageByName("go")
				// Scoped navigation borrowers: the non-retaining readers that share a parse.
				borrowTags := func(ctx context.Context, out *repomap.FileTagOutcome) error {
					return repomap.BorrowFacts(ctx, *goEntry, src, repomap.NavigationFacts, func(_ *ts.Tree, facts repomap.TreeFacts) error {
						*out = facts.FileTags("sample.go", goEntry.Name, src)
						return nil
					})
				}
				var defs []repomap.DefinitionSpan
				jobs := map[string]func(){
					"sql": func() {
						result, sqlErr = shell.Run(ctx, shell.Invocation{Args: []string{filepath.Join(dir, entry.Name), "SELECT name FROM definitions WHERE name='Run'"}, Stdout: &output, Stderr: io.Discard, Broker: broker, Budget: budget, OperationID: "one"})
					},
					"structure": func() { structureErr = borrowTags(structureContext, &structure) },
					"tags":      func() { defs, _, _, tagErr = repomap.DefinitionSpans(tagContext, "go", "sample.go", src) },
				}
				go jobs[leader]()
				synctest.Wait()
				first := parses.Load()
				delete(jobs, leader)
				for _, run := range jobs {
					go run()
				}
				synctest.Wait()
				joined := parses.Load()
				var peer repomap.FileTagOutcome
				go func() { peerErr = borrowTags(peerContext, &peer) }()
				synctest.Wait()
				close(release)
				synctest.Wait()
				testutil.FailErr(t, "sql", sqlErr)
				testutil.FailErr(t, "tags", tagErr)
				testutil.FailErr(t, "structure", structureErr)
				testutil.FailErr(t, "peer", peerErr)
				if result.Status != 0 || output.String() != "Run\n" || first != 1 || joined != 1 || parses.Load() != 2 || parser.ParseCount() != 2 || len(peer.Calls) != 1 || len(defs) != 1 || defs[0].Name != "Run" ||
					len(structure.Calls) != 1 || structure.Calls[0].Name != "next" || len(structure.Units) == 0 || len(structure.Callables) == 0 {
					t.Fatalf("parses=%d then %d then %d (adapter %d), SQL %d %q defs=%v facts=%+v", first, joined, parses.Load(), parser.ParseCount(), result.Status, &output, defs, structure)
				}
			})
		})
	}
}

func cohortFixture(t *testing.T) (*workspace.Frame, string, *sourceparse.Parser, *graph.Cache, projectpaths.DatabaseBudget, []byte) {
	t.Helper()
	ctx := t.Context()
	reg := &databaseRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "sample", Session: "chat", Actor: "coordinator"}, Roots: []workspace.Root{{ID: "r1", Label: "sample", Visible: true, Authority: "v1"}, {ID: "r2", Label: "sibling", Visible: true, Authority: "v1"}}}}
	dir := t.TempDir()
	d := workspace.NewDirectory(filepath.Join(dir, "private"), nil)
	t.Cleanup(func() { testutil.FailErr(t, "directory", d.Close()) })
	frame, err := d.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "capture", err)

	parser := sourceparse.New()
	cache := graph.NewCacheWithBudget(nil)
	t.Cleanup(func() { testutil.FailErr(t, "cache", cache.Close()) })
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "limits", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "memory", err)
	budget := projectpaths.DatabaseBudget{Memory: memory}

	src := []byte("package p\nfunc Run() { next() }\n")

	return frame, dir, parser, cache, budget, src
}

// A graph cache can join identical content after separately validating two
// command leases. If the first command's scoped tree retires mid-parse, the
// survivor must reacquire with its own observer, authorization and budget.
func TestDatabaseAnalysisCohortSurvivor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		frame, dir, parser, cache, budget, src := cohortFixture(t)
		first, cancel := context.WithCancel(t.Context())
		defer cancel()
		release := make(chan struct{})
		var owners [2]atomic.Int32
		var results [2]shell.Result
		var failures [2]error
		var outputs [2]bytes.Buffer
		var budgets [2]projectpaths.DatabaseBudget
		budgets[0] = budget
		limits, err := toolcontract.CatalogProgramMemoryLimits()
		testutil.FailErr(t, "limits", err)
		budgets[1].Memory, err = toolcontract.NewProgramMemory(limits)
		testutil.FailErr(t, "memory", err)
		for i, ctx := range []context.Context{first, t.Context()} {
			observer := tsparse.WithParseObserver(ctx, func(*ts.Language, []byte) {
				owners[i].Add(1)
				if i == 0 {
					<-release
				}
			})
			attach := databaseAnalysis(observer, parser, frame)
			op := fmt.Sprintf("invocation-%d", i)
			broker, err := frame.StoredBroker(dir, false, func(_ context.Context, key, _ string) (relation.Source, io.Closer, error) {
				id := graph.Identity{RootID: key, Label: "sample", SnapshotID: op, Visibility: "view"}
				source := graph.NewScopedSource(cache, databaseCohortView{id, src}, parser, budgets[i], attach)
				return source, source, nil
			})
			testutil.FailErr(t, "broker", err)
			go func() {
				results[i], failures[i] = shell.Run(ctx, shell.Invocation{Args: []string{filepath.Join(dir, frame.Entries()[0].Name), "SELECT name FROM definitions WHERE name='Run'"}, Stdout: &outputs[i], Broker: broker, Budget: budgets[i], OperationID: op})
			}()
			synctest.Wait()
		}
		joined := cache.Stats().Joined
		cancel()
		synctest.Wait()
		close(release)
		synctest.Wait()
		if joined != 1 || failures[0] == nil || outputs[0].Len() != 0 || failures[1] != nil || results[1].Status != 0 || outputs[1].String() != "Run\n" || parser.ParseCount() != 2 || owners[0].Load() != 1 || owners[1].Load() != 1 {
			t.Fatalf("joined=%d failures=%v results=%+v outputs=%q,%q parses=%d owners=%d,%d", joined, failures, results, outputs[0].String(), outputs[1].String(), parser.ParseCount(), owners[0].Load(), owners[1].Load())
		}
		for i, b := range budgets {
			if used := b.Memory.InUse(); used != (toolcontract.ProgramMemoryUsage{}) {
				t.Fatalf("reader %d retained %+v", i, used)
			}
		}
	})
}

// A profile pinned for a scan cannot authorize later page delivery. Drive
// the host and guest boundary through the same broker as command, including
// saved rows that need no further source reads.
func (j *databaseJourney) checkReadRevocation(t *testing.T, ctx context.Context, effective *sandbox.ToolProfile) {
	t.Helper()
	tc := *j.latest
	ctx = tools.SandboxScopeContext(ctx, tc)
	ctx, _, err := toolprofiles.NewProfilePolicyEngine(j.f.Boundary).FreezeCommandProfile(ctx, tc.ProfileID())
	testutil.FailErr(t, "freeze effective command profile", err)
	for _, probe := range []struct {
		name, file, query string
		first             any
	}{
		{"derived", "root.db", "SELECT name FROM definitions WHERE kind='function' ORDER BY name", "Callee"},
		{"peer", "peer.db", "SELECT name FROM definitions WHERE kind='function'", "Other"},
		{"saved", "root.db", "SELECT i FROM saved", int64(1)},
	} {
		t.Run("delivery-"+probe.name, func(t *testing.T) {
			limits, err := toolcontract.CatalogProgramMemoryLimits()
			testutil.FailErr(t, "limits", err)
			memory, err := toolcontract.NewProgramMemory(limits)
			testutil.FailErr(t, "memory", err)
			budget := projectpaths.DatabaseBudget{Memory: memory}
			broker, err := databaseBroker(ctx, tc, j.f.Boundary, nil, memory, tc.Host.Databases, sourceparse.New(), budget, probe.name, false)
			testutil.FailErr(t, "broker", err)
			in := shell.Invocation{Args: []string{filepath.Join(projectpaths.DatabaseDir(tc), probe.file)}, Broker: broker, Budget: budget, OperationID: probe.name}
			reader, err := shell.OpenReader(ctx, in)
			testutil.FailErr(t, "open", err)
			prior := effective.ReadGlobs
			defer func() { effective.ReadGlobs = prior }()
			defer func() { _ = reader.Close() }()
			cursor, err := reader.Execute(probe.query, shell.Parameters{})
			testutil.FailErr(t, "execute", err)
			row, err := cursor.Next()
			testutil.FailErr(t, "first row", err)
			if len(row) != 1 || row[0] != probe.first {
				t.Fatalf("initial row %v, want %v", row, probe.first)
			}
			copies := 0
			copyPage := func() error { copies++; return nil }
			testutil.FailErr(t, "copy first page", cursor.Guard(copyPage))
			effective.ReadGlobs = []string{"other/**"}
			if err := cursor.Guard(copyPage); !errors.Is(err, workspace.ErrStale) || copies != 1 {
				t.Fatalf("stale page copied %d times: %v", copies, err)
			}
			if next, err := cursor.Next(); next != nil || !errors.Is(err, workspace.ErrStale) {
				t.Fatalf("revoked cursor delivered %v: %v", next, err)
			}
		})
	}
}

type closingSink struct {
	writes int
	err    error
}

func (s *closingSink) Write(p []byte) (int, error) {
	s.writes++
	if s.err != nil {
		return 0, s.err
	}
	return len(p), nil
}

// Only the output's own stop marker, reached through single-cause wrapping,
// recovers the consumer's witness; nothing written after the stop reaches the sink.
func TestDatabaseOutputRecoversOnlyItsOwnConsumerStop(t *testing.T) {
	open := &databaseOutput{sink: &closingSink{}}
	if n, err := open.Write([]byte("row\n")); n != 4 || err != nil || open.closure(errors.New("statement failed")) != nil {
		t.Fatalf("open output write=%d,%v closure=%v", n, err, open.closure(errors.New("x")))
	}

	sink := &closingSink{err: fmt.Errorf("pipe: %w", commandprogram.ErrConsumerClosed)}
	out := &databaseOutput{sink: sink}
	_, stop := out.Write([]byte("row\n"))
	if _, again := out.Write([]byte("more\n")); !errors.Is(again, stop) || sink.writes != 1 {
		t.Fatalf("write after stop: err=%v sink writes=%d", again, sink.writes)
	}
	foreign := &databaseOutput{sink: &closingSink{err: commandprogram.ErrConsumerClosed}}
	_, foreignStop := foreign.Write(nil)
	for _, tc := range []struct {
		name    string
		err     error
		witness bool
	}{
		{"marker", stop, true},
		{"wrapped marker", fmt.Errorf("statement 2: %w", stop), true},
		{"single joined cause", errors.Join(fmt.Errorf("cleanup: %w", stop)), true},
		{"independent settlement failure", errors.Join(stop, errors.New("rollback failed")), false},
		{"another output's marker", foreignStop, false},
		{"unrelated failure", errors.New("disk full"), false},
		{"no error", nil, false},
	} {
		if got := out.closure(tc.err); (got != nil) != tc.witness || tc.witness && !errors.Is(got, commandprogram.ErrConsumerClosed) {
			t.Fatalf("%s: closure = %v (%v)", tc.name, got, tc.err)
		}
	}
}

// Each stop kind projects exactly one classification flag, and the operation
// facts come from this invocation's result alone.
func TestDatabaseStopProjectsOneClassificationPerKind(t *testing.T) {
	flags := map[shell.ErrorKind]string{
		shell.ReadOnly: "database_readonly", shell.Syntax: "database_invalid", shell.UnknownObject: "database_invalid",
		shell.Unsupported: "database_invalid", shell.UnknownName: "database_unknown_name", shell.Uncertain: "database_uncertain", shell.AlreadyPublished: "database_replay",
		shell.Stale: "database_stale", shell.Missing: "database_stale", shell.Recovery: "database_recovery",
		shell.BudgetExceeded: "database_limit", shell.ReviewDenied: "database_denied", shell.Admission: "database_admission", shell.Execution: "database_execution", shell.Interrupted: "database_interrupted",
	}
	classifications := map[string]bool{}
	for _, flag := range flags {
		if flag != "" {
			classifications[flag] = true
		}
	}
	// A charged graph limit reached by a statement stops as a budget limit.
	limit := &shell.StatementError{Index: 3, Err: fmt.Errorf("graph view: %w", graph.ErrLimit)}
	if kind := shell.Kind(limit); kind != shell.BudgetExceeded {
		t.Fatalf("graph limit kind = %q", kind)
	}
	result := shell.Result{OutputTruncated: true, UnresolvedCalls: 14, LimitedFiles: 3, Commits: []shell.Commit{{Generation: 4}, {Generation: 7}}}
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "hints", err)
	// A stop that leaves the saved state unverified must reach the person;
	// every other database stop stays quiet.
	unverified := map[shell.ErrorKind]bool{shell.Uncertain: true, shell.Stale: true, shell.Missing: true, shell.Recovery: true}
	for kind, want := range flags {
		stop := DatabaseStop(kind, limit, result)
		code, visibility := DatabaseStoppedCode, api.ToolResultUiVisibilityBenign
		if unverified[kind] {
			code, visibility = DatabaseStateUnverifiedCode, api.ToolResultUiVisibilityNormal
		}
		if got := guidance.UiVisibilityForCode(hints, stop.Code); got != visibility {
			t.Fatalf("%s: %s visibility = %s", kind, stop.Code, got)
		}
		if stop.Code != code || !stop.NoFallback || stop.Data["database_kind"] != string(kind) ||
			stop.Data["database_commits"] != int64(2) || stop.Data["database_generation"] != int64(7) ||
			stop.Data["database_partial"] != true || stop.Data["database_statement"] != int64(3) || stop.Data["database_unresolved_calls"] != int64(14) || stop.Data["database_limited_files"] != int64(3) || stop.Data["database_limited_prefix"] != true {
			t.Fatalf("%s: facts %v", kind, stop.Data)
		}
		for flag := range classifications {
			if _, set := stop.Data[flag]; set != (flag == want) {
				t.Fatalf("%s: %s set=%v in %v", kind, flag, set, stop.Data)
			}
		}
	}
	bare := DatabaseStop(shell.Stale, errors.New("lease lost"), shell.Result{})
	for _, fact := range []string{"database_statement", "database_generation", "database_unresolved_calls", "database_limited_files", "database_limited_prefix"} {
		if _, set := bare.Data[fact]; set {
			t.Fatalf("stop without statement or commit carried %s: %v", fact, bare.Data)
		}
	}
	if bare.Data["database_commits"] != int64(0) || bare.Data["database_partial"] != false {
		t.Fatalf("bare stop facts %v", bare.Data)
	}
	// Files left out by a read no path prefix narrows are counted without
	// the prefix fact.
	unscoped := DatabaseStop(shell.Execution, limit, shell.Result{LimitedFiles: 3, LimitedUnscoped: true})
	if _, set := unscoped.Data["database_limited_prefix"]; set || unscoped.Data["database_limited_files"] != int64(3) {
		t.Fatalf("unscoped stop facts %v", unscoped.Data)
	}
}

// A program counts every file its completed invocations left out at the
// resource limit and keeps narrowing conditional on every omission being
// prefix-addressable. Later successes neither clear nor reassign either fact.
func TestProgramDatabaseLimitsAttributeEveryOmission(t *testing.T) {
	cases := []struct {
		name       string
		results    []shell.Result
		wantFiles  int64
		wantPrefix bool
	}{
		{
			name:       "mixed scoped unscoped success scoped",
			results:    []shell.Result{{LimitedFiles: 3}, {LimitedFiles: 2, LimitedUnscoped: true}, {}, {LimitedFiles: 4}},
			wantFiles:  9,
			wantPrefix: false,
		},
		{
			name:       "scoped then unscoped then success",
			results:    []shell.Result{{LimitedFiles: 3}, {LimitedFiles: 2, LimitedUnscoped: true}, {}},
			wantFiles:  5,
			wantPrefix: false,
		},
		{
			name:       "unscoped then scoped then success",
			results:    []shell.Result{{LimitedFiles: 2, LimitedUnscoped: true}, {LimitedFiles: 3}, {}},
			wantFiles:  5,
			wantPrefix: false,
		},
		{
			name:       "scoped then success",
			results:    []shell.Result{{LimitedFiles: 3}, {}},
			wantFiles:  3,
			wantPrefix: true,
		},
		{
			name:       "unscoped then success",
			results:    []shell.Result{{LimitedFiles: 2, LimitedUnscoped: true}, {}},
			wantFiles:  2,
			wantPrefix: false,
		},
		{
			name:       "success only",
			results:    []shell.Result{{}, {}},
			wantFiles:  0,
			wantPrefix: false,
		},
	}
	noteLimitedFiles(nil, shell.Result{LimitedFiles: 1})
	if files, prefix := (*tools.DatabaseLimits)(nil).Summary(); files != 0 || prefix {
		t.Fatalf("nil summary = (%d, %v), want (0, false)", files, prefix)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var limited tools.DatabaseLimits
			for _, result := range tc.results {
				beforeFiles, beforePrefix := limited.Summary()
				noteLimitedFiles(&limited, result)
				afterFiles, afterPrefix := limited.Summary()
				if result.LimitedFiles == 0 && (afterFiles != beforeFiles || afterPrefix != beforePrefix) {
					t.Fatalf("success changed summary from (%d, %v) to (%d, %v)", beforeFiles, beforePrefix, afterFiles, afterPrefix)
				}
			}
			if files, prefix := limited.Summary(); files != tc.wantFiles || prefix != tc.wantPrefix {
				t.Fatalf("summary = (%d, %v), want (%d, %v)", files, prefix, tc.wantFiles, tc.wantPrefix)
			}
		})
	}
}
