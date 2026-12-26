package native

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

type diffSeedEntry struct {
	kind string // "file", "dir", "symlink"
	body string // file content or symlink target
}

type diffOp struct {
	kind string // "rename", "write", "append", "unlink", "mkdir", "rmdir", "read"
	a, b string
	body string
}

type treeEntry struct {
	kind string // "file", "dir", "symlink"
	body string
}

func seedDiffTree(t *testing.T, root string, entries map[string]diffSeedEntry) {
	t.Helper()
	// Create directories first.
	for rel, e := range entries {
		if e.kind == "dir" {
			testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Join(root, filepath.FromSlash(rel)), 0o755))
		}
	}
	for rel, e := range entries {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		switch e.kind {
		case "file":
			testutil.FailErr(t, "mkdir parent "+rel, os.MkdirAll(filepath.Dir(abs), 0o755))
			testutil.FailErr(t, "write "+rel, os.WriteFile(abs, []byte(e.body), 0o644))
		case "symlink":
			testutil.FailErr(t, "mkdir parent "+rel, os.MkdirAll(filepath.Dir(abs), 0o755))
			testutil.FailErr(t, "symlink "+rel, os.Symlink(e.body, abs))
		}
	}
}

func snapshotDiskTree(t *testing.T, root string) map[string]treeEntry {
	t.Helper()
	out := make(map[string]treeEntry)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			out[rel] = treeEntry{kind: "symlink", body: target}
		case info.IsDir():
			out[rel] = treeEntry{kind: "dir"}
		default:
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[rel] = treeEntry{kind: "file", body: string(b)}
		}
		return nil
	})
	testutil.FailErr(t, "walk "+root, err)
	return out
}

func runDiffOpOnRealDir(t *testing.T, dir string, op diffOp) string {
	t.Helper()
	absA := filepath.Join(dir, filepath.FromSlash(op.a))
	switch op.kind {
	case "rename":
		absB := filepath.Join(dir, filepath.FromSlash(op.b))
		testutil.FailErr(t, "real rename", os.Rename(absA, absB))
	case "write":
		testutil.FailErr(t, "real write", os.WriteFile(absA, []byte(op.body), 0o644))
	case "append":
		f, err := os.OpenFile(absA, os.O_WRONLY|os.O_APPEND, 0o644)
		testutil.FailErr(t, "real open append", err)
		_, err = f.WriteString(op.body)
		testutil.FailErr(t, "real write append", err)
		testutil.FailErr(t, "real close append", f.Close())
	case "unlink", "rmdir":
		testutil.FailErr(t, "real remove", os.Remove(absA))
	case "mkdir":
		testutil.FailErr(t, "real mkdir", os.Mkdir(absA, 0o755))
	case "read":
		b, err := os.ReadFile(absA)
		testutil.FailErr(t, "real read", err)
		return string(b)
	default:
		t.Fatalf("unknown op kind %q", op.kind)
	}
	return ""
}

func runDiffOpOnOverlay(t *testing.T, ctx context.Context, overlay *pythondocuments.OverlayAdapter, op diffOp) string {
	t.Helper()
	switch op.kind {
	case "rename":
		if errno := overlay.Rename(ctx, op.a, op.b); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("overlay rename %s->%s: %v", op.a, op.b, errno)
		}
	case "write":
		overlayWriteFile(t, ctx, overlay, op.a, []byte(op.body), pythonruntime.OpenWrite|pythonruntime.OpenCreate|pythonruntime.OpenTruncate)
	case "append":
		overlayWriteFile(t, ctx, overlay, op.a, []byte(op.body), pythonruntime.OpenWrite|pythonruntime.OpenAppend)
	case "unlink":
		if errno := overlay.Unlink(ctx, op.a); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("overlay unlink %s: %v", op.a, errno)
		}
	case "mkdir":
		if errno := overlay.Mkdir(ctx, op.a, 0o755); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("overlay mkdir %s: %v", op.a, errno)
		}
	case "rmdir":
		if errno := overlay.Rmdir(ctx, op.a); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("overlay rmdir %s: %v", op.a, errno)
		}
	case "read":
		f, errno := overlay.Open(ctx, pythonruntime.OpenRequest{Path: op.a, Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("overlay open read %s: %v", op.a, errno)
		}
		buf := make([]byte, 4096)
		n, rerrno := f.Read(buf)
		if rerrno != pythonruntime.ErrnoSuccess {
			t.Fatalf("overlay read %s: %v", op.a, rerrno)
		}
		_ = f.Close()
		return string(buf[:n])
	default:
		t.Fatalf("unknown op kind %q", op.kind)
	}
	return ""
}

type diffProgram struct {
	name string
	seed map[string]diffSeedEntry
	ops  []diffOp
}

func differentialSettlementPrograms() []diffProgram {
	return []diffProgram{
		{
			name: "write inside folder then swap folders",
			seed: map[string]diffSeedEntry{
				"dirA":         {kind: "dir"},
				"dirB":         {kind: "dir"},
				"dirA/one.txt": {kind: "file", body: "same\n"},
				"dirB/one.txt": {kind: "file", body: "same\n"},
			},
			ops: []diffOp{
				{kind: "write", a: "dirA/one.txt", body: "edited-in-A\n"},
				{kind: "rename", a: "dirA", b: "tmpDir"},
				{kind: "rename", a: "dirB", b: "dirA"},
				{kind: "rename", a: "tmpDir", b: "dirB"},
			},
		},
		{
			name: "edit in folder, rename folder, recreate old folder",
			seed: map[string]diffSeedEntry{
				"d":   {kind: "dir"},
				"d/x": {kind: "file", body: "old\n"},
			},
			ops: []diffOp{
				{kind: "write", a: "d/x", body: "edited\n"},
				{kind: "rename", a: "d", b: "e"},
				{kind: "mkdir", a: "d"},
				{kind: "write", a: "d/fresh.txt", body: "fresh\n"},
			},
		},
		{
			name: "rename folder then read and append untouched child",
			seed: map[string]diffSeedEntry{
				"d":   {kind: "dir"},
				"d/x": {kind: "file", body: "hello"},
			},
			ops: []diffOp{
				{kind: "rename", a: "d", b: "e"},
				{kind: "read", a: "e/x"},
				{kind: "append", a: "e/x", body: " world\n"},
			},
		},
		{
			name: "rename folder then unlink child then recreate child",
			seed: map[string]diffSeedEntry{
				"d":   {kind: "dir"},
				"d/x": {kind: "file", body: "old\n"},
				"d/y": {kind: "file", body: "stay\n"},
			},
			ops: []diffOp{
				{kind: "rename", a: "d", b: "e"},
				{kind: "unlink", a: "e/x"},
				{kind: "write", a: "e/x", body: "recreated\n"},
			},
		},
		{
			name: "rename child inside renamed folder",
			seed: map[string]diffSeedEntry{
				"d":   {kind: "dir"},
				"d/a": {kind: "file", body: "alpha\n"},
				"d/b": {kind: "file", body: "beta\n"},
			},
			ops: []diffOp{
				{kind: "rename", a: "d", b: "e"},
				{kind: "rename", a: "e/a", b: "e/c"},
				{kind: "append", a: "e/c", body: "!\n"},
			},
		},
		{
			name: "swap two symlinks",
			seed: map[string]diffSeedEntry{
				"t1.txt": {kind: "file", body: "target-1\n"},
				"t2.txt": {kind: "file", body: "target-2\n"},
				"l1":     {kind: "symlink", body: "t1.txt"},
				"l2":     {kind: "symlink", body: "t2.txt"},
			},
			ops: []diffOp{
				{kind: "rename", a: "l1", b: "tmpL"},
				{kind: "rename", a: "l2", b: "l1"},
				{kind: "rename", a: "tmpL", b: "l2"},
			},
		},
		{
			name: "rename symlink and refill old name with regular file",
			seed: map[string]diffSeedEntry{
				"target.txt": {kind: "file", body: "pointed\n"},
				"link":       {kind: "symlink", body: "target.txt"},
			},
			ops: []diffOp{
				{kind: "rename", a: "link", b: "moved_link"},
				{kind: "write", a: "link", body: "now-a-regular-file\n"},
			},
		},
		{
			name: "ring of file, folder, and symlink",
			seed: map[string]diffSeedEntry{
				"target.txt": {kind: "file", body: "pointed\n"},
				"a":          {kind: "file", body: "plain\n"},
				"b":          {kind: "dir"},
				"b/in.txt":   {kind: "file", body: "inside\n"},
				"c":          {kind: "symlink", body: "target.txt"},
			},
			ops: []diffOp{
				{kind: "write", a: "b/in.txt", body: "inside-edited\n"},
				{kind: "rename", a: "a", b: "tmp"},
				{kind: "rename", a: "b", b: "a"},
				{kind: "rename", a: "c", b: "b"},
				{kind: "rename", a: "tmp", b: "c"},
			},
		},
	}
}

func TestPythonMutationDoorDifferentialFilesFoldersAndSymlinks(t *testing.T) {
	programs := differentialSettlementPrograms()

	for _, prog := range programs {
		t.Run(prog.name, func(t *testing.T) {
			overlayDir := t.TempDir()
			realDir := t.TempDir()
			seedDiffTree(t, overlayDir, prog.seed)
			seedDiffTree(t, realDir, prog.seed)

			recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
			tctx := provenanceCtx(overlayDir, recLedger.fakeSourceLedger)
			tctx.Source.SourceLedger = recLedger
			overlay := newTestPythonOverlay(t, overlayDir, tctx)
			ctx := context.Background()

			for _, op := range prog.ops {
				wantRead := runDiffOpOnRealDir(t, realDir, op)
				gotRead := runDiffOpOnOverlay(t, ctx, overlay, op)
				if op.kind == "read" && gotRead != wantRead {
					t.Fatalf("read %s: overlay=%q, real=%q", op.a, gotRead, wantRead)
				}
			}

			report, err := overlay.Settle(ctx, true)
			testutil.FailErr(t, "settle "+prog.name, err)
			if !report.CleanCompletion {
				t.Fatalf("expected clean completion, got %+v", report)
			}

			// Part D: staging files must not appear in Published or ledger on clean completion.
			for _, pub := range report.Published {
				if strings.HasPrefix(filepath.Base(pub.Target.RelPath), ".pw-settle-") {
					t.Fatalf("clean Published contains staging target %+v", pub)
				}
				if pub.PreviousTarget != nil && strings.HasPrefix(filepath.Base(pub.PreviousTarget.RelPath), ".pw-settle-") {
					t.Fatalf("clean Published contains staging PreviousTarget %+v", pub)
				}
			}
			for _, rec := range recLedger.records {
				if strings.HasPrefix(filepath.Base(rec.Path), ".pw-settle-") || strings.HasPrefix(filepath.Base(rec.FromPath), ".pw-settle-") {
					t.Fatalf("clean SourceLedger contains staging record %+v", rec)
				}
			}

			wantTree := snapshotDiskTree(t, realDir)
			gotTree := snapshotDiskTree(t, overlayDir)
			if len(gotTree) != len(wantTree) {
				t.Fatalf("tree mismatch:\ngot:  %+v\nwant: %+v", gotTree, wantTree)
			}
			for rel, want := range wantTree {
				got, ok := gotTree[rel]
				if !ok || got != want {
					t.Fatalf("tree[%s] = %+v (ok=%v), want %+v", rel, got, ok, want)
				}
			}
		})
	}
}

func TestPythonMutationDoorStagingNamedOnMidStepFailureOnly(t *testing.T) {
	t.Run("mid-step failure names staging path and whose content it holds", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir dirA", os.MkdirAll(filepath.Join(dir, "dirA"), 0o755))
		testutil.FailErr(t, "mkdir dirB", os.MkdirAll(filepath.Join(dir, "dirB"), 0o755))
		testutil.FailErr(t, "seed dirA/one.txt", os.WriteFile(filepath.Join(dir, "dirA", "one.txt"), []byte("A\n"), 0o644))
		testutil.FailErr(t, "seed dirB/two.txt", os.WriteFile(filepath.Join(dir, "dirB", "two.txt"), []byte("B\n"), 0o644))

		recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
		tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
		tctx.Source.SourceLedger = recLedger

		// Fail on step 2 (after dirA -> .pw-settle-1 has succeeded, while .pw-settle-1 holds dirB's content).
		overlay := newTestPythonOverlayWithDeps(t, dir, tctx, nil, func(inner pythondocuments.MutationDoor) pythondocuments.MutationDoor {
			return &failOnStepDoor{inner: inner, failAtCall: 2}
		})
		ctx := context.Background()
		for _, pair := range [][2]string{{"dirA", "tmpDir"}, {"dirB", "dirA"}, {"tmpDir", "dirB"}} {
			if errno := overlay.Rename(ctx, pair[0], pair[1]); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("rename %s->%s: %v", pair[0], pair[1], errno)
			}
		}

		report, err := overlay.Settle(ctx, true)
		if !errors.Is(err, errInjectedStepFailure) {
			t.Fatalf("expected injected failure, got %v", err)
		}
		if !strings.Contains(err.Error(), ".pw-settle-1") || !strings.Contains(err.Error(), "dirB") {
			t.Fatalf("expected error to name staging path and owner, got %q", err.Error())
		}
		foundStaging := false
		for _, pub := range report.Published {
			if pub.Target.RelPath == ".pw-settle-1" {
				foundStaging = true
			}
		}
		if !foundStaging {
			t.Fatalf("expected mid-step failure Published to include .pw-settle-1, got %+v", report.Published)
		}
	})
}
