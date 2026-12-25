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

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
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
		lang := filekind.LanguageForPath(rel)
		out = append(out, graph.File{Path: filepath.ToSlash(rel), Lang: lang, Digest: hex.EncodeToString(sum[:]), Size: int64(len(raw))})
		return nil
	})
	return out, err
}

func (v *diskGraphView) Read(_ context.Context, f graph.File) ([]byte, error) {
	return os.ReadFile(filepath.Join(v.rootDir, filepath.FromSlash(f.Path)))
}

func applyPreviewToDisk(v *diskGraphView) workspace.Publish {
	return func(_ context.Context, _ relation.Intent, p relation.Preview, bases []string, prepared func([]string) error) ([]workspace.FileResult, error) {
		if err := prepared(bases); err != nil {
			return nil, err
		}
		byFile := map[string][]relation.Hunk{}
		for _, h := range p.Hunks {
			byFile[h.Path] = append(byFile[h.Path], h)
		}
		v.mu.Lock()
		defer v.mu.Unlock()
		files := slices.Sorted(maps.Keys(byFile))
		results := make([]workspace.FileResult, len(files))
		for i, rel := range files {
			full := filepath.Join(v.rootDir, filepath.FromSlash(rel))
			raw, err := os.ReadFile(full)
			if err != nil {
				results[i] = workspace.FileNotSaved
				return results, err
			}
			hs := byFile[rel]
			for j := len(hs) - 1; j >= 0; j-- {
				h := hs[j]
				if h.End > len(raw) || string(raw[h.Start:h.End]) != h.Original {
					results[i] = workspace.FileNotSaved
					return results, workspace.ErrSourceChanged
				}
				raw = append(append(append([]byte(nil), raw[:h.Start]...), []byte(h.Replacement)...), raw[h.End:]...)
			}
			if err := os.WriteFile(full, raw, 0o600); err != nil {
				results[i] = workspace.FileUnknown
				return results, err
			}
			results[i] = workspace.FileSaved
		}
		v.gen++
		return results, nil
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

func runRouteSQL(t *testing.T, fx *refactorFixture, route, opID, sqlText string) error {
	t.Helper()
	if route == "shell" {
		var out bytes.Buffer
		_, err := shell.Run(t.Context(), shell.Invocation{
			Args: []string{fx.operand, sqlText}, Broker: fx.broker, Budget: fx.budget,
			Origin: relation.Origin{SessionID: "s1", Agent: "coordinator", Turn: 1}, OperationID: opID,
			Previews: fx.reviews, AdmitWrite: func(context.Context, shell.Write) error { return nil },
			Stdout: &out, Stderr: io.Discard,
		})
		return err
	}
	st, err := fx.broker.(shell.Stager).Stage(t.Context(), fx.operand)
	testutil.FailErr(t, "stage", err)
	r, err := shell.OpenStaged(t.Context(), shell.Invocation{
		Args: []string{fx.operand}, Broker: stagedOnlyBroker{Broker: fx.broker, stage: st}, Budget: fx.budget,
		Origin: relation.Origin{SessionID: "s1", Agent: "coordinator", Turn: 1}, OperationID: opID,
		Previews: fx.reviews,
	})
	testutil.FailErr(t, "open staged", err)
	c, runErr := r.Execute(sqlText, shell.Parameters{})
	if c != nil {
		testutil.FailErr(t, "close cursor", c.Close())
	}
	testutil.FailErr(t, "close reader", r.Close())
	ch, chErr := st.Changes()
	testutil.FailErr(t, "staged changes", chErr)
	testutil.FailErr(t, "close stage", st.Close())
	if !ch.Empty() {
		t.Fatalf("staged changeset non-empty after %s: %+v", opID, ch)
	}
	return runErr
}

func TestPythonAndShellRefactorParityMultiLanguage(t *testing.T) {
	// Discover every supported (language, operation) pair from the real
	// EditCapabilities catalog and exercise grammar.Editable across all of them.
	probe := newRefactorFixture(t, map[string]string{"probe.go": "package p\nfunc old(){}\n"})
	lease, err := probe.broker.Open(t.Context(), probe.operand, true)
	testutil.FailErr(t, "open probe", err)
	caps, err := lease.Source.(relation.Planner).EditCapabilities(t.Context())
	testutil.FailErr(t, "edit capabilities", err)
	testutil.FailErr(t, "close probe", lease.Close())

	const (
		renameSQL0   = "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'fresh' FROM definitions d CROSS JOIN snapshot s WHERE d.name='old'"
		renameSQL1   = "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT s.snapshot_id,d.id,'fresh',1 FROM definitions d CROSS JOIN snapshot s WHERE d.name='old'"
		retargetSQL0 = "INSERT INTO retarget_requests(snapshot_id,site_id,expected_callee_id,replacement_id) SELECT s.snapshot_id,c.site_id,c.callee_id,d.id FROM calls c CROSS JOIN snapshot s CROSS JOIN definitions d WHERE d.name='other'"
		retargetSQL1 = "INSERT INTO retarget_requests(snapshot_id,site_id,expected_callee_id,replacement_id,preview) SELECT s.snapshot_id,c.site_id,c.callee_id,d.id,1 FROM calls c CROSS JOIN snapshot s CROSS JOIN definitions d WHERE d.name='other'"
		conflictSQL  = "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'other' FROM definitions d CROSS JOIN snapshot s WHERE d.name='old'"
	)

	expected := map[string]bool{}
	for _, lang := range filekind.SupportedLanguages() {
		if lang == "promql" {
			continue
		}
		if _, ok := grammar.Editable[lang]; !ok {
			t.Fatalf("missing grammar.Editable entry for supported language %s", lang)
		}
	}
	for _, row := range caps {
		lang, op, support := row[0].(string), row[2].(string), row[3].(string)
		if (op == "rename" || op == "retarget") && (support == "supported" || support == "partial") {
			expected[lang+"/"+op] = true
		}
	}
	tested := map[string]bool{}
	for _, row := range caps {
		lang, op, support := row[0].(string), row[2].(string), row[3].(string)
		if (op != "rename" && op != "retarget") || (support != "supported" && support != "partial") {
			continue
		}
		tc, ok := grammar.Editable[lang]
		if !ok {
			t.Fatalf("missing grammar.Editable fixture for supported %s/%s", lang, op)
		}
		tested[lang+"/"+op] = true
		t.Run(lang+"/"+op, func(t *testing.T) {
			files := map[string]string{tc.Path: tc.Source}
			sql0, sql1 := renameSQL0, renameSQL1
			if op == "retarget" {
				sql0, sql1 = retargetSQL0, retargetSQL1
			}
			// Mode A: preview=0 (default apply at commit) on both routes.
			sh0, py0 := newRefactorFixture(t, files), newRefactorFixture(t, files)
			testutil.FailErr(t, "shell preview=0", runRouteSQL(t, sh0, "shell", "sh0-"+lang+"-"+op, sql0))
			testutil.FailErr(t, "python preview=0", runRouteSQL(t, py0, "python", "py0-"+lang+"-"+op, sql0))
			shPlans0, err := sh0.reviews.List(t.Context())
			testutil.FailErr(t, "sh0 plans", err)
			pyPlans0, err := py0.reviews.List(t.Context())
			testutil.FailErr(t, "py0 plans", err)
			if len(shPlans0) != 1 || len(pyPlans0) != 1 || shPlans0[0].State != "applied" || pyPlans0[0].State != "applied" || !slices.Equal(shPlans0[0].Preview.Hunks, pyPlans0[0].Preview.Hunks) {
				t.Fatalf("preview=0 plan/hunk parity mismatch:\nshell=%+v\npython=%+v", shPlans0, pyPlans0)
			}
			shBody0, _ := os.ReadFile(filepath.Join(sh0.rootDir, tc.Path))
			pyBody0, _ := os.ReadFile(filepath.Join(py0.rootDir, tc.Path))
			if string(shBody0) != string(pyBody0) || string(pyBody0) == tc.Source {
				t.Fatalf("preview=0 file parity mismatch:\nshell=%q\npython=%q", shBody0, pyBody0)
			}

			// Mode B: preview=1 then explicit apply_requests on both routes.
			sh1, py1 := newRefactorFixture(t, files), newRefactorFixture(t, files)
			testutil.FailErr(t, "shell preview=1", runRouteSQL(t, sh1, "shell", "sh1-"+lang+"-"+op, sql1))
			testutil.FailErr(t, "python preview=1", runRouteSQL(t, py1, "python", "py1-"+lang+"-"+op, sql1))
			shPlans1, err := sh1.reviews.List(t.Context())
			testutil.FailErr(t, "sh1 plans", err)
			pyPlans1, err := py1.reviews.List(t.Context())
			testutil.FailErr(t, "py1 plans", err)
			if len(shPlans1) != 1 || len(pyPlans1) != 1 || shPlans1[0].State != "ready" || pyPlans1[0].State != "ready" || !slices.Equal(shPlans1[0].Preview.Hunks, pyPlans1[0].Preview.Hunks) {
				t.Fatalf("preview=1 plan/hunk parity mismatch:\nshell=%+v\npython=%+v", shPlans1, pyPlans1)
			}
			testutil.FailErr(t, "shell apply_requests", runRouteSQL(t, sh1, "shell", "sha-"+lang+"-"+op, fmt.Sprintf("INSERT INTO apply_requests(plan_id,digest) VALUES('%s','%s')", shPlans1[0].Intent.PlanID, shPlans1[0].Digest)))
			testutil.FailErr(t, "python apply_requests", runRouteSQL(t, py1, "python", "pya-"+lang+"-"+op, fmt.Sprintf("INSERT INTO apply_requests(plan_id,digest) VALUES('%s','%s')", pyPlans1[0].Intent.PlanID, pyPlans1[0].Digest)))
			shBody1, _ := os.ReadFile(filepath.Join(sh1.rootDir, tc.Path))
			pyBody1, _ := os.ReadFile(filepath.Join(py1.rootDir, tc.Path))
			if string(shBody1) != string(pyBody1) || string(pyBody1) != string(pyBody0) {
				t.Fatalf("preview=1+apply file parity mismatch:\nshell=%q\npython=%q\nwant=%q", shBody1, pyBody1, pyBody0)
			}

			// Mode C: conflicting rename produces matching typed refusal on both routes.
			if op == "rename" {
				shC, pyC := newRefactorFixture(t, files), newRefactorFixture(t, files)
				shErr := runRouteSQL(t, shC, "shell", "shc-"+lang, conflictSQL)
				pyErr := runRouteSQL(t, pyC, "python", "pyc-"+lang, conflictSQL)
				if shErr == nil || pyErr == nil || shell.Kind(shErr) != shell.Kind(pyErr) {
					t.Fatalf("conflict outcome parity mismatch: shell=%v (%s) python=%v (%s)", shErr, shell.Kind(shErr), pyErr, shell.Kind(pyErr))
				}
			}
		})
	}
	if !maps.Equal(tested, expected) {
		t.Fatalf("tested catalog mismatch: got %d pairs, expected %d pairs", len(tested), len(expected))
	}
}

// TestRequestIdentityIsWhatWasAsked repeats one request in every way one
// action can: by another statement and by another connection. It stays one
// request, and a different one stays separate.
func TestRequestIdentityIsWhatWasAsked(t *testing.T) {
	request := func(name string) string {
		return "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT s.snapshot_id,d.id,'" + name + "',1 FROM definitions d CROSS JOIN snapshot s WHERE d.name='old'"
	}
	for route, statements := range map[string][]string{
		"shell":  {"BEGIN;" + request("first") + ";SELECT 1;" + request("first") + ";" + request("second") + ";COMMIT"},
		"python": {request("first"), request("first"), request("second")},
	} {
		t.Run(route, func(t *testing.T) {
			fx := newRefactorFixture(t, map[string]string{"main.py": "def old():\n    return 1\n\ndef run():\n    return old()\n"})
			for _, text := range statements {
				testutil.FailErr(t, "request", runRouteSQL(t, fx, route, "action", text))
			}
			plans, err := fx.reviews.List(t.Context())
			testutil.FailErr(t, "plans", err)
			var names []string
			for _, plan := range plans {
				names = append(names, plan.Intent.Rename[0].NewName)
			}
			slices.Sort(names)
			if !slices.Equal(names, []string{"first", "second"}) {
				t.Fatalf("requests became %v", names)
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
		Namespace: fx.frame.Namespace(),
		Order:     []string{fx.entry.Name},
		Roots:     map[string]string{fx.entry.Name: fx.operand},
		Writable:  map[string]bool{fx.entry.Name: true},
		Broker:    fx.broker,
		Budget:    fx.budget,
		Refusal:   refusalKind,
		Validate: func(ctx context.Context, _ ...string) error {
			return fx.frame.Guard(ctx, keys, func() error { return nil })
		},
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
assert conn.execute("SELECT count(*) FROM catalog.edit_plans").fetchone()[0] == 0

# 2. Caught failure on unmatched request does not poison connection.
caught = False
try:
    conn.execute("INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'nobody' FROM definitions d CROSS JOIN snapshot s WHERE d.name='does_not_exist'")
except sqlite3.Error:
    caught = True
assert caught, "unmatched request must raise sqlite3.Error"

# 3. Explicit transaction commit: next read immediately sees renamed file.
conn.execute("INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'committed_fn' FROM definitions d CROSS JOIN snapshot s WHERE d.name='old'")
assert "def old():" in open("main.py").read()
conn.commit()
after = open("main.py").read()
assert "def committed_fn():" in after and "return committed_fn()" in after, after

# 4. Fresh connection: preview=1 prepares ready plan without mutating disk, then apply_requests applies at commit.
conn.close()
ac = sqlite3.connect(path)
ac.execute("INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT s.snapshot_id,d.id,'previewed_fn',1 FROM definitions d CROSS JOIN snapshot s WHERE d.name='committed_fn'")
ac.commit()
assert "def committed_fn():" in open("main.py").read()
row = ac.execute("SELECT plan_id, digest FROM catalog.edit_plans WHERE state='ready'").fetchone()
assert row is not None and row[0] and row[1], row
ac.execute("INSERT INTO apply_requests(plan_id,digest) VALUES(?,?)", (row[0], row[1]))
ac.commit()
after_apply = open("main.py").read()
assert "def previewed_fn():" in after_apply and "return previewed_fn()" in after_apply, after_apply

# 5. Uncaught failure after committed request: unclean settlement leaves committed rename applied.
ac.close()
raise RuntimeError("unclean exit after committed rename")
`, dbs.Namespace, fx.entry.Name)

	resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		RawArgs:   map[string]any{"code": program},
		ReadOnly:  true,
		CallID:    "pw04-guest",
		Actor:     "coordinator",
		View:      "primary",
		Surface:   "agent",
		Roots:     []pythondocuments.HostRootConfig{{ID: "root-A", Dir: fx.rootDir}},
		Databases: portablepython.DatabaseAccess{Open: func(context.Context, string) portablepython.Databases { return dbs }},
	})
	testutil.FailErr(t, "execute guest program", err)
	if resp.ExitCode == 0 || !strings.Contains(resp.Stderr, "unclean exit after committed rename") {
		t.Fatalf("expected uncaught guest exception after committed rename: exit=%d stdout=%q stderr=%q", resp.ExitCode, resp.Stdout, resp.Stderr)
	}
	finalBody, err := os.ReadFile(filepath.Join(fx.rootDir, "main.py"))
	testutil.FailErr(t, "read final file", err)
	if !strings.Contains(string(finalBody), "def previewed_fn():") || !strings.Contains(string(finalBody), "return previewed_fn()") {
		t.Fatalf("unclean settlement undid committed request: %q", finalBody)
	}
	if resp.Databases != nil {
		t.Fatalf("requests must not produce staged database settlement outcome: %+v", resp.Databases)
	}
}
