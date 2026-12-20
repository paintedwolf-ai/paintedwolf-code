package portablepython_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/testutil"
)

type diskGraphView struct {
	mu      sync.Mutex
	rootDir string
	rootID  string
	gen     int64
}

func (v *diskGraphView) Identity() graph.Identity {
	v.mu.Lock()
	defer v.mu.Unlock()
	return graph.Identity{RootID: v.rootID, Label: "src", SnapshotID: fmt.Sprintf("%s-g%d", v.rootID, v.gen), Visibility: "v1"}
}

func (v *diskGraphView) Validate(context.Context) error { return nil }

func (v *diskGraphView) Files(_ context.Context) ([]graph.File, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []graph.File
	err := filepath.WalkDir(v.rootDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(v.rootDir, p)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(raw)
		lang := ""
		switch filepath.Ext(rel) {
		case ".go":
			lang = "go"
		case ".py":
			lang = "python"
		case ".js":
			lang = "javascript"
		}
		out = append(out, graph.File{Path: filepath.ToSlash(rel), Lang: lang, Digest: hex.EncodeToString(sum[:]), Size: int64(len(raw))})
		return nil
	})
	return out, err
}

func (v *diskGraphView) Read(_ context.Context, f graph.File) ([]byte, error) {
	return os.ReadFile(filepath.Join(v.rootDir, filepath.FromSlash(f.Path)))
}

func applyPreviewToDisk(v *diskGraphView) workspace.Publish {
	return func(_ context.Context, _ relation.Intent, p relation.Preview, bases []string, prepared func([]string) error) (int, bool, error) {
		if err := prepared(bases); err != nil {
			return 0, false, err
		}
		byFile := map[string][]relation.Hunk{}
		for _, h := range p.Hunks {
			byFile[h.Path] = append(byFile[h.Path], h)
		}
		v.mu.Lock()
		defer v.mu.Unlock()
		committed := 0
		for _, rel := range slices.Sorted(maps.Keys(byFile)) {
			full := filepath.Join(v.rootDir, filepath.FromSlash(rel))
			raw, err := os.ReadFile(full)
			if err != nil {
				return committed, false, err
			}
			hs := byFile[rel]
			for i := len(hs) - 1; i >= 0; i-- {
				h := hs[i]
				if h.End > len(raw) || string(raw[h.Start:h.End]) != h.Original {
					return committed, false, workspace.ErrStale
				}
				raw = append(append(append([]byte(nil), raw[:h.Start]...), []byte(h.Replacement)...), raw[h.End:]...)
			}
			if err := os.WriteFile(full, raw, 0o600); err != nil {
				return committed, false, err
			}
			committed++
		}
		v.gen++
		return committed, false, nil
	}
}

type refactorFixture struct {
	rootDir string
	operand string
	entry   workspace.Entry
	frame   *workspace.Frame
	broker  shell.Broker
	budget  *stagedBudget
	reviews *workspace.Reviews
	view    *diskGraphView
}

func newRefactorFixture(t *testing.T, files map[string]string) *refactorFixture {
	t.Helper()
	rootDir, priv, mount := t.TempDir(), t.TempDir(), t.TempDir()
	for rel, body := range files {
		full := filepath.Join(rootDir, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(full), 0o750))
		testutil.FailErr(t, "write file", os.WriteFile(full, []byte(body), 0o600))
	}
	reg := &stagedRegistry{inv: workspace.Inventory{
		Scope: workspace.Scope{Project: "pw04", Session: "parity", Actor: "coordinator"},
		Roots: []workspace.Root{{ID: "root-A", Label: "src", Authority: "v1", Visible: true}},
	}}
	d := workspace.NewDirectory(priv, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close dir", d.Close()) })
	frame, err := d.Capture(t.Context(), reg, reg.inv.Scope)
	testutil.FailErr(t, "capture", err)
	entry := frame.Entries()[0]
	budget := &stagedBudget{}
	parser := sourceparse.New()
	cache := graph.NewCacheWithBudget(budget)
	t.Cleanup(func() { cache.Revoke(entry.Key) })
	view := &diskGraphView{rootDir: rootDir, rootID: entry.Key, gen: 1}
	openSrc := func(context.Context, string, string) (relation.Source, io.Closer, error) {
		s := graph.NewSourceWithBudget(cache, view, parser, budget)
		return s, s, nil
	}
	broker, err := frame.StoredBroker(mount, true, openSrc)
	testutil.FailErr(t, "broker", err)
	operand := filepath.Join(mount, entry.Name)
	propose := func(ctx context.Context, in relation.Intent) (relation.Preview, []string, error) {
		s := graph.NewSourceWithBudget(cache, view, parser, budget)
		defer func() { _ = s.Close() }()
		p, err := s.Preview(ctx, in)
		if err != nil || p.Reason != "" {
			return p, nil, err
		}
		seen := map[string]bool{}
		var bases []string
		for _, hk := range p.Hunks {
			if !seen[hk.Path] {
				seen[hk.Path] = true
				bases = append(bases, hk.Path+"@"+hk.Digest)
			}
		}
		return p, bases, nil
	}
	reviews, err := frame.Reviews(entry.Key, budget, propose)
	testutil.FailErr(t, "reviews", err)
	reviews.WithPublish(applyPreviewToDisk(view))
	t.Cleanup(reviews.Close)
	return &refactorFixture{rootDir: rootDir, operand: operand, entry: entry, frame: frame, broker: broker, budget: budget, reviews: reviews, view: view}
}

type stagedOnlyBroker struct {
	shell.Broker
	stage shell.Staging
}

func (b stagedOnlyBroker) Open(ctx context.Context, operand string, readonly bool) (*shell.Lease, error) {
	if !readonly {
		return b.stage.Lease(ctx)
	}
	return b.Broker.Open(ctx, operand, true)
}

func TestPythonAndShellRefactorParityMultiLanguage(t *testing.T) {
	cases := []struct {
		name      string
		files     map[string]string
		renameSQL string
		checkFile string
		wantSub   string
	}{
		{
			name:      "python_rename",
			files:     map[string]string{"lib.py": "def old():\n    return 1\n", "app.py": "from lib import old as h\ndef run():\n    return h()\n"},
			renameSQL: "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'fresh' FROM definitions d CROSS JOIN snapshot s WHERE d.qualified_name='lib.old'",
			checkFile: "lib.py",
			wantSub:   "def fresh():",
		},
		{
			name:      "go_rename",
			files:     map[string]string{"main.go": "package app\nfunc old() int { return 1 }\nfunc run() int { return old() }\n"},
			renameSQL: "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'fresh' FROM definitions d CROSS JOIN snapshot s WHERE d.name='old'",
			checkFile: "main.go",
			wantSub:   "func fresh()",
		},
		{
			name:      "js_rename",
			files:     map[string]string{"app.js": "function old() { return 1; }\nfunction run() { return old(); }\n"},
			renameSQL: "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'fresh' FROM definitions d CROSS JOIN snapshot s WHERE d.name='old'",
			checkFile: "app.js",
			wantSub:   "function fresh()",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sh := newRefactorFixture(t, tc.files)
			var out bytes.Buffer
			_, err := shell.Run(t.Context(), shell.Invocation{
				Args: []string{sh.operand, tc.renameSQL}, Broker: sh.broker, Budget: sh.budget,
				Origin: relation.Origin{SessionID: "s1", Agent: "coordinator", Turn: 1}, OperationID: "sh-" + tc.name,
				Previews: sh.reviews, AdmitWrite: func(context.Context, shell.Write) error { return nil },
				Stdout: &out, Stderr: io.Discard,
			})
			testutil.FailErr(t, "shell rename", err)

			py := newRefactorFixture(t, tc.files)
			st, err := py.broker.(shell.Stager).Stage(t.Context(), py.operand)
			testutil.FailErr(t, "stage", err)
			r, err := shell.OpenStaged(t.Context(), shell.Invocation{
				Args: []string{py.operand}, Broker: stagedOnlyBroker{Broker: py.broker, stage: st}, Budget: py.budget,
				Origin: relation.Origin{SessionID: "s1", Agent: "coordinator", Turn: 1}, OperationID: "py-" + tc.name,
				Previews: py.reviews,
			})
			testutil.FailErr(t, "open staged", err)
			c, err := r.Execute(tc.renameSQL, shell.Parameters{})
			testutil.FailErr(t, "staged rename", err)
			testutil.FailErr(t, "close cursor", c.Close())
			testutil.FailErr(t, "close reader", r.Close())
			ch, err := st.Changes()
			testutil.FailErr(t, "staged changes", err)
			testutil.FailErr(t, "close stage", st.Close())
			if !ch.Empty() {
				t.Fatalf("staged changeset non-empty after rename: %+v", ch)
			}

			shFile, err := os.ReadFile(filepath.Join(sh.rootDir, tc.checkFile))
			testutil.FailErr(t, "read shell file", err)
			pyFile, err := os.ReadFile(filepath.Join(py.rootDir, tc.checkFile))
			testutil.FailErr(t, "read python file", err)
			if string(shFile) != string(pyFile) || !strings.Contains(string(pyFile), tc.wantSub) {
				t.Fatalf("parity mismatch:\nshell:\n%s\npython:\n%s", shFile, pyFile)
			}
		})
	}
}

func TestPythonGuestRenameCommitAndRollbackBoundary(t *testing.T) {
	svc := newRealPortablePythonService(t)
	if !svc.WorkspaceAvailable() {
		t.Fatal("missing verified importer")
	}
	fx := newRefactorFixture(t, map[string]string{
		"main.py": "def old():\n    return 1\n\ndef run():\n    return old()\n",
	})

	keys := []string{fx.entry.Key}
	dbs := portablepython.Databases{
		Namespace:   fx.frame.Namespace(),
		Order:       []string{fx.entry.Name},
		Roots:       map[string]string{fx.entry.Name: fx.operand},
		Writable:    map[string]bool{fx.entry.Name: true},
		Broker:      fx.broker,
		Budget:      fx.budget,
		Validate:    func(ctx context.Context) error { return fx.frame.Guard(ctx, keys, func() error { return nil }) },
		Origin:      relation.Origin{SessionID: "s1", Agent: "coordinator", Turn: 1},
		OperationID: "guest-pw04",
		Previews:    map[string]shell.Previews{fx.entry.Name: fx.reviews},
	}

	program := fmt.Sprintf(`
import os, sqlite3
path = os.path.join(os.environ[%q], %q)
conn = sqlite3.connect(path)

# 1. Insert rename then rollback: file unchanged and no plan created.
conn.execute("INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'rolled_back' FROM definitions d CROSS JOIN snapshot s WHERE d.name='old'")
conn.rollback()
assert "def old():" in open("main.py").read()
assert conn.execute("SELECT count(*) FROM howl.edit_plans").fetchone()[0] == 0

# 2. Insert rename then commit: next read immediately sees renamed file.
conn.execute("INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'committed_fn' FROM definitions d CROSS JOIN snapshot s WHERE d.name='old'")
assert "def old():" in open("main.py").read()
conn.commit()
after = open("main.py").read()
assert "def committed_fn():" in after and "return committed_fn()" in after, after

# 3. Reconnect to observe updated graph, preview=1 prepares ready plan without mutating disk; apply_requests applies it at commit.
conn.close()
conn = sqlite3.connect(path)
conn.execute("INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT s.snapshot_id,d.id,'final_fn',1 FROM definitions d CROSS JOIN snapshot s WHERE d.name='committed_fn'")
conn.commit()
assert "def committed_fn():" in open("main.py").read()
row = conn.execute("SELECT plan_id, digest FROM howl.edit_plans WHERE state='ready'").fetchone()
assert row is not None and row[0] and row[1], row
conn.execute("INSERT INTO apply_requests(plan_id,digest) VALUES(?,?)", (row[0], row[1]))
conn.commit()
final_text = open("main.py").read()
assert "def final_fn():" in final_text and "return final_fn()" in final_text, final_text
conn.close()
print("ok")
`, dbs.Namespace, fx.entry.Name)

	resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		RawArgs:   map[string]any{"code": program},
		ReadOnly:  true,
		CallID:    "pw04-guest",
		Actor:     "coordinator",
		View:      "primary",
		Surface:   "agent",
		Roots:     []pythondocuments.HostRootConfig{{ID: "root-A", Dir: fx.rootDir}},
		Databases: func(context.Context, string) (portablepython.Databases, error) { return dbs, nil },
	})
	testutil.FailErr(t, "execute guest program", err)
	if resp.ExitCode != 0 || resp.Stdout != "ok\n" {
		t.Fatalf("guest failed: exit=%d stdout=%q stderr=%q stop=%+v", resp.ExitCode, resp.Stdout, resp.Stderr, resp.Stop)
	}
	if resp.Databases != nil {
		t.Fatalf("requests must not produce staged database settlement outcome: %+v", resp.Databases)
	}
}
