package promptrender

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// One Go file with one resolved call. Each taught surface has an expected
// result derived from this source, not from the program text.
const pythonFixturePath, pythonFixture = "source.go", "package src\nfunc Caller() { parse() }\nfunc parse() {}\n"

var pythonSurfaceOutput = map[string]string{
	PythonStanding: "(1,)\n",
	PythonHelp:     "source.go 2\n",
}

// Execute every distinct program taught in an eligible database cell in the
// staged guest, bound to exactly the namespace and basename the cell names.
func TestDatabasePythonProgramsExecute(t *testing.T) {
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "LoadStock failed", err)
	sum, err := RunCartesianMatrix(ctx, stock)
	contractcheck.FailErr(t, "RunCartesianMatrix failed", err)
	mappedRead := 0
	for p, n := range sum.PythonPrograms {
		if !p.Writable {
			mappedRead += n
		}
	}
	if sum.PythonCells == 0 || mappedRead != sum.PythonCells {
		t.Fatalf("%d eligible cells, %d mapped to read programs", sum.PythonCells, mappedRead)
	}
	surfaces, namespaces := map[string]bool{}, map[string]bool{}
	writePrograms := 0
	for p := range sum.PythonPrograms {
		surfaces[p.Surface], namespaces[p.Namespace] = true, true
		if p.Writable {
			writePrograms++
		}
	}
	if len(surfaces) != len(pythonSurfaceOutput) || len(namespaces) < 2 || writePrograms == 0 {
		t.Fatalf("programs cover surfaces %v, namespaces %v, writePrograms=%d", surfaces, namespaces, writePrograms)
	}
	svc := databaseGuest(t)
	programs := slices.SortedFunc(maps.Keys(sum.PythonPrograms), func(a, b PythonProgram) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Basename, b.Basename), cmp.Compare(a.Surface, b.Surface), cmp.Compare(a.Code, b.Code))
	})
	t.Logf("%d eligible cells teach %d distinct programs (%d write)", sum.PythonCells, len(programs), writePrograms)
	for _, p := range programs {
		resp := runDatabaseProgram(t, svc, p)
		w := resp.Workspace
		if p.Writable {
			if !resp.CleanCompletion || resp.ExitCode != 0 || w.Partial != 0 || w.Refused != 0 || resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePublished {
				t.Fatalf("write %s %s/%s taught by %d cells: exit=%d clean=%t stderr=%q databases=%+v usage=%+v", p.Surface, p.Namespace, p.Basename, sum.PythonPrograms[p], resp.ExitCode, resp.CleanCompletion, resp.Stderr, resp.Databases, w)
			}
			continue
		}
		if !resp.CleanCompletion || resp.ExitCode != 0 || resp.Stdout != pythonSurfaceOutput[p.Surface] || w.Rows != 1 || w.Partial != 0 || w.Refused != 0 {
			t.Fatalf("%s %s/%s taught by %d cells: exit=%d clean=%t stdout=%q stderr=%q usage=%+v", p.Surface, p.Namespace, p.Basename, sum.PythonPrograms[p], resp.ExitCode, resp.CleanCompletion, resp.Stdout, resp.Stderr, w)
		}
	}
}

func databaseGuest(t *testing.T) *portablepython.Service {
	t.Helper()
	image, err := portablepython.DiscoverImageDir()
	if err != nil {
		if os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" {
			t.Fatalf("required guest image unavailable: %v", err)
		}
		t.Skip("staged portable Python image unavailable")
	}
	svc, err := portablepython.NewService(context.Background(), portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	contractcheck.FailErr(t, "open guest", err)
	t.Cleanup(func() { contractcheck.FailErr(t, "close guest", svc.Close(context.Background())) })
	if !svc.WorkspaceAvailable() {
		t.Fatal("guest has no verified database integration")
	}
	return svc
}

type fixtureRegistry struct{ workspace.Inventory }

func (r fixtureRegistry) WithInventory(_ context.Context, fn func(workspace.Inventory) error) error {
	return fn(r.Inventory)
}

type fixtureView struct{ key string }

func (v fixtureView) Identity() graph.Identity {
	return graph.Identity{RootID: v.key, Label: "root", SnapshotID: "1", Visibility: "owner"}
}
func (fixtureView) Files(context.Context) ([]graph.File, error) {
	return []graph.File{{Path: pythonFixturePath, Lang: filekind.LanguageForPath(pythonFixturePath), Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(pythonFixture))), Size: int64(len(pythonFixture))}}, nil
}
func (fixtureView) Read(_ context.Context, f graph.File) ([]byte, error) {
	if f.Path != pythonFixturePath {
		return nil, os.ErrNotExist
	}
	return []byte(pythonFixture), nil
}
func (fixtureView) Validate(ctx context.Context) error { return ctx.Err() }

type fixtureBudget struct{ held atomic.Int64 }

// Root-less reservations are allowed: the guest device charges its response
// buffer to the session rather than to one root.
func (b *fixtureBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	if n < 0 {
		return nil, graph.ErrLimit
	}
	if b.held.Add(n) > 256<<20 {
		b.held.Add(-n)
		return nil, graph.ErrLimit
	}
	return func() { b.held.Add(-n) }, nil
}

// The public namespace and basename are the cell's facts. A real frame,
// broker, graph source and parser stand behind the single private operand.
func runDatabaseProgram(t *testing.T, svc *portablepython.Service, p PythonProgram) *portablepython.ToolResponse {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	reg := fixtureRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: "s", Actor: "a"}, Roots: []workspace.Root{{ID: "fixture", Label: "root", Visible: true, Authority: "visible", ReadOnly: !p.Writable}}}}
	directory := workspace.NewDirectory(filepath.Join(dir, "private"), nil)
	defer func() { contractcheck.FailErr(t, "close directory", directory.Close()) }()
	frame, err := directory.Capture(ctx, reg, reg.Scope)
	contractcheck.FailErr(t, "capture frame", err)
	entries := frame.Entries()
	if len(entries) != 1 {
		t.Fatalf("frame has %d entries", len(entries))
	}
	// The cache retains syntax under its own budget, as in production.
	budget, retained := &fixtureBudget{}, &fixtureBudget{}
	cache := graph.NewCacheWithBudget(retained)
	broker, err := frame.StoredBroker("/db", p.Writable, func(_ context.Context, key, _ string) (relation.Source, io.Closer, error) {
		src := graph.NewSourceWithBudget(cache, fixtureView{key}, sourceparse.New(), budget)
		return src, src, nil
	})
	contractcheck.FailErr(t, "stored broker", err)
	keys := []string{entries[0].Key}
	validate := func(ctx context.Context) error { return frame.Guard(ctx, keys, func() error { return nil }) }
	writableMap := map[string]bool{}
	if p.Writable {
		writableMap[p.Basename] = true
	}
	resp, err := svc.ExecuteTool(ctx, portablepython.ToolRequest{
		RawArgs:  map[string]any{"code": p.Code},
		ReadOnly: !p.Writable, CallID: "cartesian", Actor: "coordinator", View: "primary", Surface: "agent",
		Roots: []pythondocuments.HostRootConfig{{ID: "visible", Dir: t.TempDir(), ReadOnly: !p.Writable}},
		Databases: func(context.Context, string) (portablepython.Databases, error) {
			return portablepython.Databases{
				Namespace: p.Namespace,
				Order:     []string{p.Basename},
				Roots:     map[string]string{p.Basename: "/db/" + entries[0].Name},
				Writable:  writableMap,
				Broker:    broker,
				Budget:    budget,
				Validate:  validate,
			}, nil
		},
	})
	contractcheck.FailErr(t, "execute taught program", err)
	for _, e := range entries {
		cache.Revoke(e.Key)
	}
	if held, kept := budget.held.Load(), retained.held.Load(); held != 0 || kept != 0 {
		t.Fatalf("%d query and %d retained bytes still charged", held, kept)
	}
	if strings.Contains(resp.Stderr, "/db/") {
		t.Fatal("guest saw the private operand")
	}
	return resp
}

// TestDatabaseSQLWriteExamplesExecute prepares and executes every taught SQL
// write form from the Cartesian sweep against the advertised session database
// schema.
func TestDatabaseSQLWriteExamplesExecute(t *testing.T) {
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "LoadStock failed", err)
	sum, err := RunCartesianMatrix(ctx, stock)
	contractcheck.FailErr(t, "RunCartesianMatrix failed", err)
	if len(sum.SQLWritePrograms) == 0 {
		t.Fatal("Cartesian sweep taught zero SQL write examples")
	}
	for prog := range sum.SQLWritePrograms {
		dir := t.TempDir()
		reg := fixtureRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: "s", Actor: "a"}, Roots: []workspace.Root{{ID: "fixture", Label: "root", Visible: true, Authority: "visible", ReadOnly: false}}}}
		directory := workspace.NewDirectory(filepath.Join(dir, "private"), nil)
		defer func() { contractcheck.FailErr(t, "close directory", directory.Close()) }()
		frame, err := directory.Capture(ctx, reg, reg.Scope)
		contractcheck.FailErr(t, "capture frame", err)
		entries := frame.Entries()
		budget, retained := &fixtureBudget{}, &fixtureBudget{}
		cache := graph.NewCacheWithBudget(retained)
		broker, err := frame.StoredBroker("/db", true, func(_ context.Context, key, _ string) (relation.Source, io.Closer, error) {
			src := graph.NewSourceWithBudget(cache, fixtureView{key}, sourceparse.New(), budget)
			return src, src, nil
		})
		contractcheck.FailErr(t, "stored broker", err)
		res, err := shell.Run(ctx, shell.Invocation{
			Operand: "/db/" + entries[0].Name,
			SQL:     prog.SQL,
			Broker:  broker,
			Budget:  budget,
		})
		contractcheck.FailErr(t, "execute taught SQL write "+prog.SQL, err)
		if res.Status != 0 || len(res.Commits) != 1 {
			t.Fatalf("SQL write %q: status=%d commits=%d", prog.SQL, res.Status, len(res.Commits))
		}
		for _, e := range entries {
			cache.Revoke(e.Key)
		}
	}
}

// TestReadOnlyCellRenderingWriteFormFails is the failing control: a read-only
// database cell that renders a plan or table write form must fail the sweep.
func TestReadOnlyCellRenderingWriteFormFails(t *testing.T) {
	t.Parallel()
	const cleanReadOnly = "Query definitions in session databases with sqlite3. Source tables are read-only. TEMP tables are not saved."
	if err := checkNoWriteFormsInReadOnlyCell(cleanReadOnly); err != nil {
		t.Fatalf("clean read-only cell failed: %v", err)
	}
	for _, injected := range []string{
		`sqlite3 "$db/records.db" "INSERT INTO plan(label) VALUES ('Run tests')"`,
		`sqlite3 "$db/src.db" "CREATE TABLE IF NOT EXISTS session_notes(item TEXT)"`,
		`db.commit()`,
	} {
		if err := checkNoWriteFormsInReadOnlyCell(cleanReadOnly + "\n" + injected); err == nil {
			t.Fatalf("read-only cell with injected write form %q unexpectedly passed", injected)
		}
	}
}
