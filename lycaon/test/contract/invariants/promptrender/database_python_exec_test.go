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
	"github.com/lycaon/lycaon/internal/testutil/bundledpython"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// One Go file with one resolved call. The expected help result is derived
// from this source, not from the program text.
const pythonFixturePath, pythonFixture = "source.go", "package src\nfunc Caller() { parse() }\nfunc parse() {}\n"

const pythonHelpOutput = "source.go 2\n"

// Execute every distinct program taught in an eligible database cell in the
// staged guest, bound to exactly the namespace and basename the cell names.
// The guest is opened first so a missing image costs no matrix build.
func TestDatabasePythonProgramsExecute(t *testing.T) {
	svc := databaseGuest(t)
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "LoadStock failed", err)
	sum, err := RunCartesianMatrix(ctx, stock)
	contractcheck.FailErr(t, "RunCartesianMatrix failed", err)
	mapped := 0
	for _, n := range sum.PythonPrograms {
		mapped += n
	}
	if sum.PythonCells == 0 || mapped != sum.PythonCells {
		t.Fatalf("%d eligible cells, %d mapped to programs", sum.PythonCells, mapped)
	}
	surfaces, namespaces := map[string]bool{}, map[string]bool{}
	for p := range sum.PythonPrograms {
		surfaces[p.Surface], namespaces[p.Namespace] = true, true
	}
	if len(surfaces) != 1 || !surfaces[PythonHelp] || len(namespaces) < 2 {
		t.Fatalf("programs cover surfaces %v and namespaces %v", surfaces, namespaces)
	}
	programs := slices.SortedFunc(maps.Keys(sum.PythonPrograms), func(a, b PythonProgram) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Basename, b.Basename), cmp.Compare(a.Surface, b.Surface), cmp.Compare(a.Code, b.Code))
	})
	t.Logf("%d eligible cells teach %d distinct programs", sum.PythonCells, len(programs))
	for _, p := range programs {
		resp := runDatabaseProgram(t, svc, p)
		w := resp.Workspace
		if !resp.CleanCompletion || resp.ExitCode != 0 || resp.Stdout != pythonHelpOutput || w.Rows != 1 || w.Partial != 0 || w.Refused != 0 {
			t.Fatalf("%s %s/%s taught by %d cells: exit=%d clean=%t stdout=%q stderr=%q usage=%+v", p.Surface, p.Namespace, p.Basename, sum.PythonPrograms[p], resp.ExitCode, resp.CleanCompletion, resp.Stdout, resp.Stderr, w)
		}
	}
}

func databaseGuest(t *testing.T) *portablepython.Service {
	t.Helper()
	image, err := portablepython.DiscoverImageDir()
	if err != nil {
		bundledpython.Missing(t, false, err)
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
func (fixtureView) Files(_ context.Context, _ graph.Reads) ([]graph.File, error) {
	return []graph.File{{Path: pythonFixturePath, Lang: filekind.LanguageForPath(pythonFixturePath), Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(pythonFixture))), Size: int64(len(pythonFixture))}}, nil
}
func (fixtureView) Read(_ context.Context, f graph.File) ([]byte, error) {
	if f.Path != pythonFixturePath {
		return nil, os.ErrNotExist
	}
	return []byte(pythonFixture), nil
}
func (fixtureView) Validate(ctx context.Context) error { return ctx.Err() }
func (fixtureView) PythonPackageMarker(context.Context, string) (graph.PackageMarker, error) {
	return graph.PackageMarkerAbsent, nil
}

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
	reg := fixtureRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: "s", Actor: "a"}, Roots: []workspace.Root{{ID: "fixture", Label: "root", Visible: true, Authority: "visible", ReadOnly: true}}}}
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
	broker, err := frame.StoredBroker("/db", false, func(_ context.Context, key, _ string) (relation.Source, io.Closer, error) {
		src := graph.NewSourceWithBudget(cache, fixtureView{key}, sourceparse.New(), budget)
		return src, src, nil
	})
	contractcheck.FailErr(t, "stored broker", err)
	keys := []string{entries[0].Key}
	validate := func(ctx context.Context) error { return frame.Guard(ctx, keys, func() error { return nil }) }
	resp, err := svc.ExecuteTool(ctx, portablepython.ToolRequest{
		RawArgs:  map[string]any{"code": p.Code},
		ReadOnly: true, CallID: "cartesian", Actor: "coordinator", View: "primary", Surface: "agent",
		Roots: []pythondocuments.HostRootConfig{{ID: "visible", Dir: t.TempDir()}},
		Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) portablepython.Databases {
			return portablepython.Databases{
				Namespace: p.Namespace,
				Order:     []string{p.Basename},
				Roots:     map[string]string{p.Basename: "/db/" + entries[0].Name},
				Broker:    broker,
				Budget:    budget,
				Validate:  validate,
				Refusal:   func(err error) (string, string) { return string(shell.Kind(err)), string(shell.Kind(err)) },
			}
		}},
	})
	contractcheck.FailErr(t, "execute taught program", err)
	contractcheck.FailErr(t, "close cache", cache.Close())
	if held, kept := budget.held.Load(), retained.held.Load(); held != 0 || kept != 0 {
		t.Fatalf("%d query and %d retained bytes still charged", held, kept)
	}
	if strings.Contains(resp.Stderr, "/db/") {
		t.Fatal("guest saw the private operand")
	}
	return resp
}
