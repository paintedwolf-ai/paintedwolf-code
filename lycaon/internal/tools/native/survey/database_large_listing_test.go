package survey

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func newBoundedDatabaseView(t *testing.T, root string, stateLimit int64) (*DatabaseView, *graph.Source, *workspace.Frame, *toolcontract.ProgramMemory) {
	t.Helper()
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	inventory := databaseRoots{workspace.Inventory{
		Scope: workspace.Scope{Project: "p", Session: tc.Identity.SessionID, Actor: "reader"},
		Roots: []workspace.Root{{ID: "r1", Label: "root", Visible: true, ReadOnly: true, Authority: "visible"}},
	}}
	dir := workspace.NewDirectory(filepath.Join(t.TempDir(), "session"), func() error { return graph.ErrRevoked })
	t.Cleanup(func() { testutil.FailErr(t, "close directory", dir.Close()) })
	frame, err := dir.Capture(t.Context(), inventory, inventory.Scope)
	testutil.FailErr(t, "frame", err)
	tc.Host.Databases = frame
	boundary := testfixture.Boundary(t)
	scope, err := boundary.CompileReadScope(t.Context(), root, tc.ProfileID())
	testutil.FailErr(t, "scope", err)
	mem, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 64 << 20, State: stateLimit})
	testutil.FailErr(t, "program memory", err)
	revisions := native.ExecutionRevisions{Boundary: boundary, Memory: mem}
	reads := revisions.InventorySources(tc, tc.Source.Roots[0].ID, graph.MaxFileBytes, graph.MaxHeaderBytes)
	t.Cleanup(reads.Close)
	v := &DatabaseView{
		Root:          tc.Source.Roots[0],
		Tools:         tc,
		Scope:         scope,
		IdentityValue: graph.Identity{RootID: frame.Entries()[0].Key, SnapshotID: "head", Label: "root", Visibility: scope.Key},
		Boundary:      boundary,
		Memory:        mem,
		Capture:       reads.Capture,
	}
	cache := graph.NewCacheWithBudget(projectpaths.DatabaseBudget{Memory: mem})
	src := graph.NewSourceWithBudget(cache, v, sourceparse.New(), projectpaths.DatabaseBudget{Memory: mem})
	t.Cleanup(func() {
		_ = src.Close()
		v.Close()
		_ = cache.Close()
		if usage := mem.InUse(); usage != (toolcontract.ProgramMemoryUsage{}) {
			t.Errorf("retained after close: %+v", usage)
		}
	})
	return v, src, frame, mem
}

func TestDatabaseViewLargeListingAndDefinitionsExceedingProgramMemory(t *testing.T) {
	root := t.TempDir()
	gittest.Init(t, root)
	const fileCount = 170
	padding := strings.Repeat("// padding line for source size exceeding state memory budget\n", 384)
	for i := range fileCount {
		name := fmt.Sprintf("f%02d.go", i)
		srcText := fmt.Sprintf("package sample\n\n%s\nfunc Fn%02d() int { return %d }\n", padding, i, i)
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, name), []byte(srcText), 0600))
	}
	gittest.CommitAll(t, root, "seed")

	// 170 files * ~24 KiB = ~4.1 MiB of source text, >3x the 1.25 MiB state budget
	// (git.LocalTreeCacheBytes + 256 KiB).
	const stateLimit = git.LocalTreeCacheBytes + (256 << 10)
	v, src, _, _ := newBoundedDatabaseView(t, root, stateLimit)
	ctx := t.Context()

	snap, err := src.Load(ctx, []string{"files", "definitions"})
	testutil.FailErr(t, "load files and definitions", err)
	if len(snap.Tables["files"]) != fileCount {
		t.Fatalf("files count = %d, want %d", len(snap.Tables["files"]), fileCount)
	}
	seenDefs := map[string]bool{}
	for _, row := range snap.Tables["definitions"] {
		for _, cell := range row {
			if s, ok := cell.(string); ok && strings.HasPrefix(s, "Fn") {
				seenDefs[s] = true
			}
		}
	}
	for i := range fileCount {
		want := fmt.Sprintf("Fn%02d", i)
		if !seenDefs[want] {
			t.Fatalf("missing definition %s (got %d definitions)", want, len(snap.Tables["definitions"]))
		}
	}

	// Historical view over the committed tree obeys the same identity-only rule.
	base, err := v.Base(ctx, graph.ReadsPath)
	testutil.FailErr(t, "open base view", err)
	baseFiles, err := base.Files(ctx, graph.ReadsPath)
	testutil.FailErr(t, "list base files", err)
	if len(baseFiles) != fileCount {
		t.Fatalf("base files count = %d, want %d", len(baseFiles), fileCount)
	}
	for _, bf := range baseFiles {
		raw, err := base.Read(ctx, bf)
		testutil.FailErr(t, "read base blob "+bf.Path, err)
		if int64(len(raw)) != bf.Size {
			t.Fatalf("base Read(%s) len = %d, want %d", bf.Path, len(raw), bf.Size)
		}
	}
}

func TestDatabaseViewVerifyPinnedMemoryLimitReportsLimitNotChange(t *testing.T) {
	root := t.TempDir()
	body := "package sample\n\n" + strings.Repeat("// pad\n", 512) + "func Only() {}\n"
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "a.go"), []byte(body), 0600))

	const stateLimit = 256 << 10
	v, src, frame, mem := newBoundedDatabaseView(t, root, stateLimit)
	origCapture := v.Capture
	var calls atomic.Int32
	var hold func()
	t.Cleanup(func() {
		if hold != nil {
			hold()
		}
	})
	v.Capture = func(ctx context.Context, abs string) (sourceview.InventoryCapture, error) {
		n := calls.Add(1)
		if n == 1 {
			captured, err := origCapture(ctx, abs)
			captured.Seen = fspath.FileObservation{}
			return captured, err
		}
		if n == 2 {
			// Fill remaining state memory right before verifyPinned re-reads a.go,
			// and grow the file slightly so even dropping the earlier held text
			// cannot make the second capture fit.
			testutil.FailErr(t, "grow a.go", os.WriteFile(abs, []byte(body+strings.Repeat("// grow\n", 512)), 0600))
			free, err := mem.ReserveProgramState(ctx, stateLimit-int64(len(body))-1024)
			if err != nil {
				return sourceview.InventoryCapture{}, err
			}
			hold = free
		}
		return origCapture(ctx, abs)
	}

	// Run through the real sqlite3 shell command path so shell.Kind and
	// projectpaths.DatabaseStop observe the exact error returned by verifyPinned.
	dbDir := t.TempDir()
	broker, err := frame.StoredBroker(dbDir, false, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return src, io.NopCloser(strings.NewReader("")), nil
	})
	testutil.FailErr(t, "stored broker", err)
	dbPath := filepath.Join(dbDir, frame.Entries()[0].Name)

	res, runErr := shell.Run(t.Context(), shell.Invocation{
		Args:   []string{dbPath, "SELECT count(*) FROM files"},
		Broker: broker,
		Budget: projectpaths.DatabaseBudget{Memory: mem},
	})
	if runErr == nil {
		t.Fatal("expected sqlite3 command to fail when verifyPinned hits program memory limit")
	}
	if errors.Is(runErr, graph.ErrRevoked) {
		t.Fatalf("verifyPinned memory limit misclassified as ErrRevoked: %v", runErr)
	}
	if !errors.Is(runErr, graph.ErrLimit) {
		t.Fatalf("verifyPinned memory limit err = %v, want graph.ErrLimit", runErr)
	}
	kind := shell.Kind(runErr)
	if kind != shell.BudgetExceeded {
		t.Fatalf("shell.Kind = %q, want %q (err=%v)", kind, shell.BudgetExceeded, runErr)
	}
	stop := projectpaths.DatabaseStop(kind, runErr, res)
	if stop.Code != policycode.CommandDatabaseStopped || stop.Data["database_reason"] != string(shell.BudgetExceeded) {
		t.Fatalf("DatabaseStop = code=%q data=%v, want %q / %q", stop.Code, stop.Data, policycode.CommandDatabaseStopped, shell.BudgetExceeded)
	}
}

func TestDatabaseViewFileChangedBetweenListingAndReadRevokesWithoutDeliveringNewText(t *testing.T) {
	root := t.TempDir()
	filePath := filepath.Join(root, "a.go")
	testutil.FailErr(t, "write initial", os.WriteFile(filePath, []byte("package sample\n\nfunc BeforeEdit() {}\n"), 0600))

	v, src, _, _ := newBoundedDatabaseView(t, root, 64<<20)
	ctx := t.Context()

	files, err := v.Files(ctx, graph.ReadsPath)
	testutil.FailErr(t, "initial list", err)
	if len(files) != 1 || files[0].Path != "a.go" {
		t.Fatalf("initial files = %+v, want [a.go]", files)
	}

	// Modify file on disk after listing completed and before Read/Load parses it.
	testutil.FailErr(t, "overwrite file", os.WriteFile(filePath, []byte("package sample\n\nfunc AfterEdit() {}\n"), 0600))

	if raw, err := v.Read(ctx, files[0]); !errors.Is(err, graph.ErrRevoked) || raw != nil {
		t.Fatalf("Read after disk edit = (%q, %v), want (nil, graph.ErrRevoked)", raw, err)
	}
	snap, err := src.Load(ctx, []string{"definitions"})
	if !errors.Is(err, graph.ErrRevoked) {
		t.Fatalf("Load(definitions) after disk edit err = %v, want graph.ErrRevoked", err)
	}
	if len(snap.Tables["definitions"]) != 0 {
		t.Fatalf("Load(definitions) delivered %d rows after disk edit, want 0", len(snap.Tables["definitions"]))
	}
}

func TestDatabaseViewPlainReadErrorReportsUnreadableNotChange(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ioErr error
	}{
		{"too_many_open_files", &os.PathError{Op: "open", Path: "/secret/internal/path/a.go", Err: syscall.EMFILE}},
		{"disk_io_error", &os.PathError{Op: "read", Path: "/secret/internal/path/a.go", Err: syscall.EIO}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "a.go"), []byte("package sample\n\nfunc Only() {}\n"), 0600))

			v, src, frame, mem := newBoundedDatabaseView(t, root, 64<<20)
			origCapture := v.Capture
			var calls atomic.Int32
			v.Capture = func(ctx context.Context, abs string) (sourceview.InventoryCapture, error) {
				n := calls.Add(1)
				if n == 1 {
					captured, err := origCapture(ctx, abs)
					captured.Seen = fspath.FileObservation{}
					return captured, err
				}
				if n == 2 {
					return sourceview.InventoryCapture{}, tc.ioErr
				}
				return origCapture(ctx, abs)
			}

			dbDir := t.TempDir()
			broker, err := frame.StoredBroker(dbDir, false, func(context.Context, string, string) (relation.Source, io.Closer, error) {
				return src, io.NopCloser(strings.NewReader("")), nil
			})
			testutil.FailErr(t, "stored broker", err)
			dbPath := filepath.Join(dbDir, frame.Entries()[0].Name)

			res, runErr := shell.Run(t.Context(), shell.Invocation{
				Args:   []string{dbPath, "SELECT count(*) FROM files"},
				Broker: broker,
				Budget: projectpaths.DatabaseBudget{Memory: mem},
			})
			if runErr == nil {
				t.Fatal("expected sqlite3 command to fail on plain OS read error")
			}
			if errors.Is(runErr, graph.ErrRevoked) {
				t.Fatalf("plain read error misclassified as ErrRevoked: %v", runErr)
			}
			if !errors.Is(runErr, workspace.ErrUnreadable) {
				t.Fatalf("plain read error = %v, want workspace.ErrUnreadable", runErr)
			}
			if strings.Contains(runErr.Error(), "/secret/internal/path") {
				t.Fatalf("plain read error leaked OS path: %v", runErr)
			}
			kind := shell.Kind(runErr)
			if kind != shell.Unreadable {
				t.Fatalf("shell.Kind = %q, want %q (err=%v)", kind, shell.Unreadable, runErr)
			}
			stop := projectpaths.DatabaseStop(kind, runErr, res)
			if stop.Code != policycode.CommandDatabaseStateUnverified || stop.Data["database_reason"] != string(shell.Unreadable) {
				t.Fatalf("DatabaseStop = code=%q data=%v, want %q / %q", stop.Code, stop.Data, policycode.CommandDatabaseStateUnverified, shell.Unreadable)
			}
		})
	}
}

func TestDatabaseViewOversizedFileListedByNameAndIsolatesIncompleteFolder(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "mkdir small", os.MkdirAll(filepath.Join(root, "small"), 0o700))
	testutil.FailErr(t, "mkdir huge", os.MkdirAll(filepath.Join(root, "huge"), 0o700))
	testutil.FailErr(t, "write small", os.WriteFile(filepath.Join(root, "small", "a.go"), []byte("package small\n\nfunc Hello() {}\n"), 0o600))
	oversized := make([]byte, graph.MaxFileBytes+1)
	for i := range oversized {
		oversized[i] = ' '
	}
	testutil.FailErr(t, "write huge", os.WriteFile(filepath.Join(root, "huge", "big.go"), oversized, 0o600))

	_, src, frame, mem := newBoundedDatabaseView(t, root, 64<<20)
	dbDir := t.TempDir()
	broker, err := frame.StoredBroker(dbDir, false, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return src, io.NopCloser(strings.NewReader("")), nil
	})
	testutil.FailErr(t, "stored broker", err)
	dbPath := filepath.Join(dbDir, frame.Entries()[0].Name)

	// 1. Listing files includes the oversized file by name with complete status 0.
	var filesOut strings.Builder
	res, err := shell.Run(t.Context(), shell.Invocation{
		Args:   []string{dbPath, "SELECT path FROM files ORDER BY path"},
		Broker: broker,
		Budget: projectpaths.DatabaseBudget{Memory: mem},
		Stdout: &filesOut,
	})
	testutil.FailErr(t, "SELECT files", err)
	if res.Status != 0 || res.IncompleteEvidence {
		t.Fatalf("SELECT files status=%d incomplete=%v, want 0/false", res.Status, res.IncompleteEvidence)
	}
	if got := strings.TrimSpace(filesOut.String()); got != "huge/big.go\nsmall/a.go" {
		t.Fatalf("SELECT files = %q, want both huge/big.go and small/a.go", got)
	}

	// 2. Querying definitions in another folder (small/) is completely unaffected (status 0).
	var smallOut strings.Builder
	res, err = shell.Run(t.Context(), shell.Invocation{
		Args:   []string{dbPath, "SELECT name FROM definitions WHERE path LIKE 'small/%' ORDER BY name"},
		Broker: broker,
		Budget: projectpaths.DatabaseBudget{Memory: mem},
		Stdout: &smallOut,
	})
	testutil.FailErr(t, "SELECT small definitions", err)
	if res.Status != 0 || res.IncompleteEvidence {
		t.Fatalf("small/ definitions status=%d incomplete=%v, want 0/false", res.Status, res.IncompleteEvidence)
	}
	if !strings.Contains(smallOut.String(), "Hello") {
		t.Fatalf("small/ definitions = %q, want Hello", smallOut.String())
	}

	// 3. Querying definitions in the oversized file's own folder (huge/) is incomplete (status 3).
	var hugeOut strings.Builder
	res, err = shell.Run(t.Context(), shell.Invocation{
		Args:   []string{dbPath, "SELECT name FROM definitions WHERE path LIKE 'huge/%'"},
		Broker: broker,
		Budget: projectpaths.DatabaseBudget{Memory: mem},
		Stdout: &hugeOut,
	})
	testutil.FailErr(t, "SELECT huge definitions", err)
	if res.Status != 3 || !res.IncompleteEvidence {
		t.Fatalf("huge/ definitions status=%d incomplete=%v, want 3/true", res.Status, res.IncompleteEvidence)
	}
}

func TestDatabaseViewProjectOverLimitReturnsIncompleteAndSingleFolderStaysComplete(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "mkdir small", os.MkdirAll(filepath.Join(root, "small"), 0o700))
	testutil.FailErr(t, "mkdir bulk", os.MkdirAll(filepath.Join(root, "bulk"), 0o700))
	testutil.FailErr(t, "write small", os.WriteFile(filepath.Join(root, "small", "a.go"), []byte("package small\n\nfunc KeepMe() {}\n"), 0o600))
	for i := range 1200 {
		name := fmt.Sprintf("m%04d.py", i)
		body := fmt.Sprintf("def fn_%04d():\n    return %d\n", i, i)
		testutil.FailErr(t, "write py", os.WriteFile(filepath.Join(root, "bulk", name), []byte(body), 0o600))
	}

	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	inventory := databaseRoots{workspace.Inventory{
		Scope: workspace.Scope{Project: "p", Session: tc.Identity.SessionID, Actor: "reader"},
		Roots: []workspace.Root{{ID: "r1", Label: "root", Visible: true, ReadOnly: true, Authority: "visible"}},
	}}
	dir := workspace.NewDirectory(filepath.Join(t.TempDir(), "session"), func() error { return graph.ErrRevoked })
	t.Cleanup(func() { testutil.FailErr(t, "close directory", dir.Close()) })
	frame, err := dir.Capture(t.Context(), inventory, inventory.Scope)
	testutil.FailErr(t, "frame", err)
	tc.Host.Databases = frame
	boundary := testfixture.Boundary(t)
	scope, err := boundary.CompileReadScope(t.Context(), root, tc.ProfileID())
	testutil.FailErr(t, "scope", err)
	// Working budget = shell sessionBytes (7 MiB + 32 KiB) + 1.47 MiB headroom:
	// enough for listing 1201 files (~713 KiB) plus parsing one small folder (~260 KiB),
	// but smaller than listing plus moduleInventory over 1200 Python files (~1.9 MiB).
	// Retained syntax uses its own account, matching production command_database.
	mem, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: (8 << 20) + (512 << 10), State: 64 << 20})
	testutil.FailErr(t, "program memory", err)
	retainedMem, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 64 << 20, State: 64 << 20})
	testutil.FailErr(t, "retained memory", err)
	revisions := native.ExecutionRevisions{Boundary: boundary, Memory: mem}
	reads := revisions.InventorySources(tc, tc.Source.Roots[0].ID, graph.MaxFileBytes, graph.MaxHeaderBytes)
	t.Cleanup(reads.Close)
	v := &DatabaseView{
		Root:          tc.Source.Roots[0],
		Tools:         tc,
		Scope:         scope,
		IdentityValue: graph.Identity{RootID: frame.Entries()[0].Key, SnapshotID: "head", Label: "root", Visibility: scope.Key},
		Boundary:      boundary,
		Memory:        mem,
		Capture:       reads.Capture,
		Head:          reads.Head,
	}
	cache := graph.NewCacheWithBudget(projectpaths.DatabaseBudget{Memory: retainedMem})
	src := graph.NewSourceWithBudget(cache, v, sourceparse.New(), projectpaths.DatabaseBudget{Memory: mem})
	t.Cleanup(func() {
		_ = src.Close()
		v.Close()
		_ = cache.Close()
	})
	dbDir := t.TempDir()
	broker, err := frame.StoredBroker(dbDir, false, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return src, io.NopCloser(strings.NewReader("")), nil
	})
	testutil.FailErr(t, "stored broker", err)
	dbPath := filepath.Join(dbDir, frame.Entries()[0].Name)

	// 1. Unscoped query over definitions hits memory limit -> incomplete answer (status 3), NOT a stop.
	var allOut strings.Builder
	res, err := shell.Run(t.Context(), shell.Invocation{
		Args:   []string{dbPath, "SELECT count(*) FROM definitions"},
		Broker: broker,
		Budget: projectpaths.DatabaseBudget{Memory: mem},
		Stdout: &allOut,
	})
	testutil.FailErr(t, "unscoped definitions over limit should shed, not stop", err)
	if res.Status != 3 || !res.IncompleteEvidence {
		t.Fatalf("unscoped definitions status=%d incomplete=%v, want 3/true", res.Status, res.IncompleteEvidence)
	}
	if strings.TrimSpace(allOut.String()) == "" {
		t.Fatal("unscoped definitions returned no count row")
	}

	// 2. Folder-scoped query on small/ stays complete (status 0).
	var smallOut strings.Builder
	res, err = shell.Run(t.Context(), shell.Invocation{
		Args:   []string{dbPath, "SELECT name FROM definitions WHERE path LIKE 'small/%'"},
		Broker: broker,
		Budget: projectpaths.DatabaseBudget{Memory: mem},
		Stdout: &smallOut,
	})
	testutil.FailErr(t, "small/ definitions", err)
	if res.Status != 0 || res.IncompleteEvidence {
		t.Fatalf("small/ definitions status=%d incomplete=%v, want 0/false", res.Status, res.IncompleteEvidence)
	}
	if !strings.Contains(smallOut.String(), "KeepMe") {
		t.Fatalf("small/ definitions = %q, want KeepMe", smallOut.String())
	}
}
