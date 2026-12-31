package toolhost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tsparse/tsparsetest"
	"github.com/lycaon/lycaon/pkg/api"
	ts "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

type databaseRegistry struct{ workspace.Inventory }

func (r *databaseRegistry) WithInventory(_ context.Context, fn func(workspace.Inventory) error) error {
	return fn(r.Inventory)
}

type dynamicDatabaseRegistry struct {
	fn func(context.Context) (workspace.Inventory, error)
}

func (r *dynamicDatabaseRegistry) WithInventory(ctx context.Context, fn func(workspace.Inventory) error) error {
	inv, err := r.fn(ctx)
	if err != nil {
		return err
	}
	return fn(inv)
}

type databaseCohortView struct {
	id  graph.Identity
	src []byte
}

func (v databaseCohortView) Identity() graph.Identity { return v.id }
func (v databaseCohortView) Files(_ context.Context, _ graph.Reads) ([]graph.File, error) {
	return []graph.File{{Path: "sample.go", Lang: "go", Size: int64(len(v.src)), Digest: fmt.Sprintf("%x", sha256.Sum256(v.src))}}, nil
}
func (v databaseCohortView) Read(context.Context, graph.File) ([]byte, error) { return v.src, nil }
func (v databaseCohortView) Validate(ctx context.Context) error               { return ctx.Err() }
func (v databaseCohortView) PythonPackageMarker(context.Context, string) (graph.PackageMarker, error) {
	return graph.PackageMarkerAbsent, nil
}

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
				goEntry := grammars.DetectLanguageByName("go")
				release := make(chan struct{})
				tsparsetest.AtStart(t, goEntry.Language(), func() { <-release })
				var parses tsparsetest.Counter
				attach := databaseAnalysis(parses.Count(ctx), parser, frame)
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
				borrowTags := func(ctx context.Context, out *repomap.FileTagOutcome) error {
					return repomap.BorrowFacts(ctx, *goEntry, src, func(_ *ts.Tree, facts repomap.TreeFacts) error {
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
				if result.Status != 0 || output.String() != "Run\n" || first != 1 || joined != 1 || parses.Load() != 2 || len(peer.Definitions) != 1 || len(defs) != 1 || defs[0].Name != "Run" ||
					len(structure.Definitions) != 1 || structure.Definitions[0].Name != "Run" {
					t.Fatalf("parses=%d then %d then %d, SQL %d %q defs=%v facts=%+v", first, joined, parses.Load(), result.Status, &output, defs, structure)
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
// survivor must reacquire under its own operation, authorization and budget.
func TestDatabaseAnalysisCohortSurvivor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		frame, dir, parser, cache, budget, src := cohortFixture(t)
		first, cancel := context.WithCancel(t.Context())
		defer cancel()
		release := make(chan struct{})
		tsparsetest.AtStart(t, grammars.DetectLanguageByName("go").Language(), func() { <-release })
		var owners [2]tsparsetest.Counter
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
			attach := databaseAnalysis(owners[i].Count(ctx), parser, frame)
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
		if joined != 1 || failures[0] == nil || outputs[0].Len() != 0 || failures[1] != nil || results[1].Status != 0 || outputs[1].String() != "Run\n" || owners[0].Load() != 1 || owners[1].Load() != 1 {
			t.Fatalf("joined=%d failures=%v results=%+v outputs=%q,%q owners=%d,%d", joined, failures, results, outputs[0].String(), outputs[1].String(), owners[0].Load(), owners[1].Load())
		}
		for i, b := range budgets {
			if used := b.Memory.InUse(); used != (toolcontract.ProgramMemoryUsage{}) {
				t.Fatalf("reader %d retained %+v", i, used)
			}
		}
	})
}

func TestDatabaseWriteUsesCommandInput(t *testing.T) {
	for _, form := range []string{"literal", "stdin", "substitution"} {
		t.Run(form, func(t *testing.T) {
			f, _, _, _ := recordsFixture(t, []string{"root"})
			const command = `sqlite3 "$db/root.db"`
			if got := callComposedProgram(t, f, command+` 'CREATE TABLE work(id INTEGER); INSERT INTO work VALUES (1),(2);'`); got.Status != 0 {
				t.Fatalf("seed rows: %+v", got)
			}
			const statement = "DELETE FROM work WHERE id = 1"
			source := command + " '" + statement + "'"
			if form != "literal" {
				testutil.FailErr(t, "write input", os.WriteFile(filepath.Join(f.Dir, "delete.sql"), []byte(statement), 0600))
				source = command + " < delete.sql"
				if form == "substitution" {
					source = command + ` "$(cat delete.sql)"`
				}
			}
			if got := callComposedProgram(t, f, source); got.Status != 0 {
				t.Fatalf("delete: %+v", got)
			}
			if got := callComposedProgram(t, f, command+` 'SELECT id FROM work'`); got.Status != 0 || got.Stdout != "2\n" {
				t.Fatalf("only row 2 should remain: %+v", got)
			}
		})
	}
}

func TestDatabaseRequiresUTF8Input(t *testing.T) {
	f, _, _, _ := recordsFixture(t, []string{"root"})
	const command = `sqlite3 "$db/root.db"`
	if got := callComposedProgram(t, f, command+` "CREATE TABLE work(name TEXT); INSERT INTO work VALUES ('é東京�');"`); got.Status != 0 {
		t.Fatalf("seed row: %+v", got)
	}
	run := func(input string, reason shell.ErrorKind) {
		t.Helper()
		testutil.FailErr(t, "write input", os.WriteFile(filepath.Join(f.Dir, "input.sql"), []byte("SELECT 1;\n"+input), 0600))
		got := callComposedProgram(t, f, command+" < input.sql")
		if got.Status == 0 || got.Refusal == nil || got.Refusal.Details["database_reason"] != string(reason) || got.Refusal.Details["database_line"] != float64(2) {
			t.Errorf("input %q: want %s, got %+v", input, reason, got)
		}
	}
	for _, bad := range []string{"\xff", "\xfe"} {
		run("DELETE FROM work WHERE name = '"+bad+"'", shell.Syntax)
		run(".parameter set :name '"+bad+"'\nDELETE FROM work WHERE name = :name", shell.Syntax)
	}
	if got := callComposedProgram(t, f, command+` 'SELECT name FROM work'`); got.Status != 0 || got.Stdout != "é東京�\n" {
		t.Fatalf("unexpected change after rejected input: %+v", got)
	}
	if got := callComposedProgram(t, f, command+` "DELETE FROM work WHERE name = 'é東京�' RETURNING name"`); got.Status != 0 || got.Stdout != "é東京�\n" {
		t.Fatalf("valid non-ASCII delete: %+v", got)
	}
}

// A profile pinned for a scan cannot authorize later page delivery. Drive
// the host and guest boundary through the same broker as command, including
// saved rows that need no further source reads.
func TestDatabaseBrokerReadRevocation(t *testing.T) {
	ctx := t.Context()
	f := newComposedProgramFixture(t)
	peer := t.TempDir()
	testutil.FailErr(t, "seed root", os.WriteFile(filepath.Join(f.Dir, "source.go"), []byte("package src\nfunc Caller(){ Callee() }\nfunc Callee(){}\n"), 0600))
	testutil.FailErr(t, "seed peer", os.WriteFile(filepath.Join(peer, "peer.go"), []byte("package peer\nfunc Other(){}\n"), 0600))
	classes, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	testutil.FailErr(t, "compile profile effects", err)
	effective := sandbox.ToolProfile{ID: "fixture", Tools: map[string]bool{"command": true}, CommandEffects: classes}
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{effective} })
	defer f.Boundary.SetProfileSource(nil)

	liveCtx := sandbox.WithSessionID(context.Background(), f.Session)
	initialRootScope, err := f.Boundary.CompileReadScope(liveCtx, f.Dir, "fixture")
	testutil.FailErr(t, "initial root scope", err)
	initialPeerScope, err := f.Boundary.CompileReadScope(liveCtx, peer, "fixture")
	testutil.FailErr(t, "initial peer scope", err)
	reg := &dynamicDatabaseRegistry{fn: func(_ context.Context) (workspace.Inventory, error) {
		rootScope, err := f.Boundary.CompileReadScope(liveCtx, f.Dir, "fixture")
		if err != nil {
			return workspace.Inventory{}, err
		}
		peerScope, err := f.Boundary.CompileReadScope(liveCtx, peer, "fixture")
		if err != nil {
			return workspace.Inventory{}, err
		}
		return workspace.Inventory{
			Scope: workspace.Scope{Project: "p", Session: f.Session, Actor: "fixture"},
			Roots: []workspace.Root{
				{ID: "root", Label: "root", Variable: "root", Authority: rootScope.Key, Visible: true},
				{ID: "peer", Label: "peer", Variable: "peer", Authority: peerScope.Key, Visible: true},
			},
		}, nil
	}}
	private := filepath.Join(t.TempDir(), "databases", "session")
	testutil.FailErr(t, "prepare private dir", os.MkdirAll(private, 0700))
	d := workspace.NewDirectory(private, func() error {
		rootScope, err := f.Boundary.CompileReadScope(liveCtx, f.Dir, "fixture")
		if err != nil || rootScope.Key != initialRootScope.Key {
			return workspace.ErrStale
		}
		peerScope, err := f.Boundary.CompileReadScope(liveCtx, peer, "fixture")
		if err != nil || peerScope.Key != initialPeerScope.Key {
			return workspace.ErrStale
		}
		return nil
	})
	defer func() { testutil.FailErr(t, "close directory", d.Close()) }()
	frame, err := d.Capture(ctx, reg, workspace.Scope{Project: "p", Session: f.Session, Actor: "fixture"})
	testutil.FailErr(t, "capture inventory", err)

	roots := []projectroot.RootRef{
		{ID: "root", Label: "root", Path: f.Dir, IsPrimary: true},
		{ID: "peer", Label: "peer", Path: peer},
	}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: "fixture", ProjectID: "p", SessionID: f.Session},
		Source:   tools.InvocationSource{Roots: roots, ActiveRootID: "root", SourceWorkspaceKind: api.SourceWorkspaceKindProject},
		Host:     tools.InvocationHost{Databases: frame, SessionScratchDir: f.ScratchDir, SessionOutputDir: f.OutputDir},
	}
	f.Configure = func(c *tools.ToolContext) {
		c.Source.Roots = roots
		c.Source.ActiveRootID = "root"
		c.Host.Databases = frame
	}
	seed := callComposedProgram(t, f, `sqlite3 "$db/root.db" "CREATE TABLE saved(i INTEGER); INSERT INTO saved VALUES (1),(2);"`)
	if seed.Status != 0 {
		t.Fatalf("seed saved table: %+v", seed)
	}

	ctx = tools.SandboxScopeContext(ctx, tc)
	ctx, _, err = toolprofiles.NewProfilePolicyEngine(f.Boundary).FreezeCommandProfile(ctx, tc.ProfileID())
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
			broker, err := databaseBroker(ctx, tc, f.Boundary, nil, memory, tc.Host.Databases, sourceparse.New(), budget, probe.name, false)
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

func TestDatabaseTransactionEnd(t *testing.T) {
	const command = `sqlite3 "$db/root.db" `
	for _, earlier := range []bool{false, true} {
		for _, tc := range []struct {
			name, body, output, saved string
			stops                     bool
		}{
			{"end", "INSERT INTO work VALUES (2) RETURNING id;", "", "", true},
			{"quit", "INSERT INTO work VALUES (2) RETURNING id;\n.quit\nCOMMIT;", "", "", true},
			{"rollback", "INSERT INTO work VALUES (2) RETURNING id; ROLLBACK;", "", "", false},
			{"savepoint", "INSERT INTO work VALUES (2) RETURNING id; SAVEPOINT s; INSERT INTO work VALUES (3) RETURNING id; ROLLBACK TO s; COMMIT;", "2\n", "2\n", false},
			{"split", "INSERT INTO work VALUES (2) RETURNING id;' 'COMMIT;", "2\n", "2\n", false},
			{"read", "SELECT 7;", "7\n", "", false},
		} {
			t.Run(fmt.Sprintf("%s/earlier=%t", tc.name, earlier), func(t *testing.T) {
				f, _, _, _ := recordsFixture(t, []string{"root"})
				if seed := callComposedProgram(t, f, command+"'CREATE TABLE work(id INTEGER);'"); seed.Status != 0 {
					t.Fatalf("create table: %+v", seed)
				}
				prefix, saved, commits := "", "", 0
				if earlier {
					prefix, saved, commits = "INSERT INTO work VALUES (1);\n", "1\n", 1
				}
				got := callComposedProgram(t, f, command+"'"+prefix+"BEGIN;\n"+tc.body+"'")
				if got.Stdout != tc.output || got.UncertainEffects != 0 {
					t.Errorf("transaction output or certainty: %+v", got)
				}
				if tc.stops {
					if got.Status == 0 || got.Refusal == nil || got.Refusal.Code != policycode.CommandDatabaseStopped.String() || got.CompletedEffects != commits {
						t.Errorf("expected stop with %d saved effects: %+v", commits, got)
					} else {
						d := got.Refusal.Details
						if d["database_reason"] != string(shell.UncommittedTransaction) ||
							d["database_commits"] != float64(commits) || d["database_resume_line"] != float64(commits+1) ||
							d["database_resume_text"] != "`BEGIN`" || d["database_resume_saved"] != nil ||
							(earlier && d["database_generation"] != float64(2)) || (!earlier && d["database_generation"] != nil) {
							t.Errorf("saved state and resume position: %+v", d)
						}
					}
				} else if got.Status != 0 || got.Refusal != nil {
					t.Errorf("unexpected transaction stop: %+v", got)
				}
				check := callComposedProgram(t, f, command+"'SELECT id FROM work ORDER BY id;'")
				if check.Status != 0 || check.Stdout != saved+tc.saved {
					t.Fatalf("saved rows: %+v, want %q", check, saved+tc.saved)
				}
			})
		}
	}
}

func TestDatabaseRollbackRowLimit(t *testing.T) {
	const command = `sqlite3 "$db/root.db" `
	for _, rollback := range []string{"ROLLBACK", "ROLLBACK TO s"} {
		t.Run(rollback, func(t *testing.T) {
			f, _, _, _ := recordsFixture(t, []string{"root"})
			end := ""
			if rollback == "ROLLBACK TO s" {
				end = "COMMIT;"
			}
			got := callComposedProgram(t, f, command+`'CREATE TABLE work(id INTEGER);
BEGIN;
SAVEPOINT s;
INSERT INTO work VALUES (1);
WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<10000) SELECT x FROM n;
`+rollback+`;
INSERT INTO work VALUES (2) RETURNING id;
SELECT sum(id) FROM work;
`+end+"'")
			if got.Status != 0 || got.Stdout != "2\n2\n" {
				t.Errorf("after discarding pending rows: status=%d output bytes=%d refusal=%+v", got.Status, len(got.Stdout), got.Refusal)
			}
			check := callComposedProgram(t, f, command+"'SELECT id FROM work;'")
			if check.Status != 0 || check.Stdout != "2\n" {
				t.Fatalf("saved rows after rollback: %+v", check)
			}
		})
	}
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

// noCommandStop lists the kinds only a copy between chats, a receipt check or a
// restore meets.
var noCommandStop = map[shell.ErrorKind]bool{shell.AlreadyPublished: true}

// Every stop a command can meet names its reason to a policy that explains it,
// or raises a code of its own. The operation facts come from this invocation's
// result alone.
func TestDatabaseStopNamesOneExplainedReason(t *testing.T) {
	policies, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load policies", err)
	// A charged graph limit reached by a statement stops as a budget limit.
	limit := &shell.StatementError{Index: 3, At: shell.Position{Line: 3, Text: "SELECT 1"}, Err: fmt.Errorf("graph view: %w", graph.ErrLimit)}
	if kind := shell.Kind(limit); kind != shell.BudgetExceeded {
		t.Fatalf("graph limit kind = %q", kind)
	}
	result := shell.Result{OutputTruncated: true, UnresolvedCalls: 14, LimitedFiles: 3, Commits: []shell.Commit{{Generation: 4}, {Generation: 7}}}
	for _, kind := range shell.AllErrorKindValues() {
		if noCommandStop[kind] {
			continue
		}
		stopped := *limit
		if kind == shell.RecordsCoded {
			stopped.Err = &scan.DrilldownReject{Code: policycode.ScanNotFound}
		}
		stop := projectpaths.DatabaseStop(kind, &stopped, result)
		// A stop that leaves the saved state unverified must reach the person.
		if quiet := stop.Code.UIVisibility() == api.ToolResultUiVisibilityBenign; quiet == kind.IsStateUnverified() {
			t.Fatalf("%s: %s quiet=%v", kind, stop.Code, quiet)
		}
		reason, _ := stop.Data["database_reason"].(string)
		table := policies.HintCodes[stop.Code.String()].Reasons
		if (table != nil) != (reason == string(kind)) || table == nil && reason != "" || table != nil && table.Words[reason].Cause == "" {
			t.Fatalf("%s: %s reason %q, explained by %+v", kind, stop.Code, reason, table)
		}
		if asked, _ := stop.Data["database_query"].(bool); asked != (kind == shell.RecordsCoded) {
			t.Fatalf("%s: %s says it answers a query: %v", kind, stop.Code, asked)
		}
		if !stop.NoFallback ||
			stop.Data["database_commits"] != int64(2) || stop.Data["database_generation"] != int64(7) ||
			stop.Data["database_partial"] != true || stop.Data["database_line"] != int64(3) || stop.Data["database_text"] != "`SELECT 1`" || stop.Data["database_unresolved_calls"] != int64(14) || stop.Data["database_limited_files"] != int64(3) || stop.Data["database_limited_prefix"] != true {
			t.Fatalf("%s: facts %v", kind, stop.Data)
		}
	}
	for _, reached := range []hardening.Limit{{Time: 15 * time.Second}, {Instructions: 25_000_000}} {
		stop := projectpaths.DatabaseStop(shell.BudgetExceeded, &shell.StatementError{Index: 1, Err: &reached}, shell.Result{})
		if stop.Data["database_limit_seconds"] != int64(reached.Time/time.Second) || stop.Data["database_limit_instructions"] != reached.Instructions {
			t.Fatalf("facts of %v: %v", &reached, stop.Data)
		}
	}
	// A limit on size or number reaches the person with its own value.
	for _, reached := range []struct {
		err  error
		text string
	}{
		{&hardening.Limit{Bound: hardening.BoundStatement, Max: hardening.MaxSQL}, "One SQL statement may be 64 KiB long at most."},
		{&hardening.Limit{Bound: hardening.BoundRows, Max: 10_000}, "One call may read 10000 rows at most."},
		{shell.Quota(hardening.BoundSession, 256<<20), "All databases of a session together may hold 256 MiB at most."},
		{graph.ErrLimit, "Query fewer files."},
	} {
		if _, text := databaseGuestRefusal(reached.err); !strings.HasSuffix(text, reached.text) {
			t.Fatalf("%v reads %q, want %q", reached.err, text, reached.text)
		}
	}
	bare := projectpaths.DatabaseStop(shell.Stale, errors.New("lease lost"), shell.Result{})
	for _, fact := range []string{"database_line", "database_text", "database_resume_line", "database_generation", "database_unresolved_calls", "database_limited_files", "database_limited_prefix"} {
		if _, set := bare.Data[fact]; set {
			t.Fatalf("stop without statement or commit carried %s: %v", fact, bare.Data)
		}
	}
	if bare.Data["database_commits"] != int64(0) || bare.Data["database_partial"] != false {
		t.Fatalf("bare stop facts %v", bare.Data)
	}
	// Files left out by a read no path prefix narrows are counted without
	// the prefix fact.
	unscoped := projectpaths.DatabaseStop(shell.Execution, limit, shell.Result{LimitedFiles: 3, LimitedUnscoped: true})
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
	if files, prefix := (*workspace.StatementLimits)(nil).Summary(); files != 0 || prefix {
		t.Fatalf("nil summary = (%d, %v), want (0, false)", files, prefix)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var limited workspace.StatementLimits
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

func TestDatabaseAddressSpellings(t *testing.T) {
	for _, state := range []string{"available", "unreadable"} {
		t.Run(state, func(t *testing.T) {
			f, _, frame, launches := recordsFixture(t, []string{"project"})
			normal := policycode.CommandDatabaseOperandProtected
			if state == "unreadable" {
				configure := f.Configure
				f.Configure = func(tc *tools.ToolContext) {
					configure(tc)
					tc.Host.Databases = nil
					tc.Host.DatabaseFault = workspace.ErrUnreadable
				}
				normal = policycode.CommandDatabaseStateUnverified
			}
			var tc tools.ToolContext
			f.Configure(&tc)
			label := "@" + frame.Namespace()
			for _, prefix := range []string{
				label, "/" + label, strings.ToUpper(label), "file:" + label,
				"file:///" + label, "file://localhost/" + label, "file:%40" + frame.Namespace(), "$" + frame.Namespace(),
			} {
				want := normal
				if state == "available" && prefix == "file:///"+label {
					// Repeated leading separators are a managed but noncanonical address.
					want = policycode.CommandDatabaseNameUnknown
				}
				if state == "unreadable" {
					_, err := projectpaths.NewProgramPaths(t.Context(), f.Boundary, tc, prefix)
					reject := toolrejection.AsToolReject(err)
					if reject == nil || reject.Code != want || reject.Data["database_reason"] != string(shell.Unreadable) {
						t.Errorf("cwd %q: %v", prefix, err)
					}
				}
				for _, name := range []string{"cat", "yq"} {
					script := name + " \"" + prefix + "/project.db\""
					out := callComposedProgram(t, f, script)
					if out.Refusal == nil || out.Refusal.Code != want.String() || out.Status == 0 || out.CompletedEffects != 0 || out.Stdout != "" ||
						state == "unreadable" && out.Refusal.Details["database_reason"] != string(shell.Unreadable) {
						t.Errorf("%s: status=%d stop=%s refusal=%+v", script, out.Status, out.StopCode, out.Refusal)
					}
				}
			}
			testutil.FailErr(t, "write local input", os.WriteFile(filepath.Join(f.Dir, "input.yaml"), []byte("answer: 42\n"), 0o600))
			if out := callComposedProgram(t, f, "yq '.answer' input.yaml"); out.Status != 0 || out.Stdout != "42\n" || launches.Load() != 0 {
				t.Fatalf("ordinary expression: stdout=%q status=%d launches=%d", out.Stdout, out.Status, launches.Load())
			}
		})
	}
}
