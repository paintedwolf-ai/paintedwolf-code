package workspace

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
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

type intentTestSource struct {
	rootDir string
	rootID  string
	snapID  string
	files   map[string]string
	defs    map[string]intentDef
	calls   map[string]intentCall
	onDisk  bool
}

type intentDef struct {
	id, name, qual, kind, path string
	start, end                 int
}

type intentCall struct {
	siteID, caller, callee, calleeID, path string
	start, end                             int
}

func newIntentTestSource(t *testing.T, rootID string) *intentTestSource {
	t.Helper()
	dir := t.TempDir()
	s := &intentTestSource{
		rootDir: dir,
		rootID:  rootID,
		snapID:  "snap-v1",
		files:   map[string]string{},
		defs:    map[string]intentDef{},
		calls:   map[string]intentCall{},
		onDisk:  true,
	}
	s.setFile(t, "main.go", "package app\nfunc Alpha() {}\nfunc Run() { Alpha() }\n")
	s.setFile(t, "beta.go", "package app\nfunc Beta() {}\n")
	s.defs["def-alpha"] = intentDef{id: "def-alpha", name: "Alpha", qual: "app.Alpha", kind: "func", path: "main.go", start: 17, end: 22}
	s.defs["def-beta"] = intentDef{id: "def-beta", name: "Beta", qual: "app.Beta", kind: "func", path: "beta.go", start: 17, end: 21}
	s.calls["site-1"] = intentCall{siteID: "site-1", caller: "Run", callee: "Alpha", calleeID: "def-alpha", path: "main.go", start: 41, end: 46}
	return s
}

func (s *intentTestSource) setFile(t *testing.T, rel, body string) {
	t.Helper()
	s.files[rel] = body
	if s.onDisk {
		testutil.FailErr(t, "write fixture file", os.WriteFile(filepath.Join(s.rootDir, rel), []byte(body), 0o600))
	}
}

func (s *intentTestSource) digest(rel string) string {
	data, err := os.ReadFile(filepath.Join(s.rootDir, rel))
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (s *intentTestSource) Load(_ context.Context, tables []string) (relation.Snapshot, error) {
	out := relation.Snapshot{ID: s.snapID, Tables: map[string][][]any{}}
	for _, p := range slices.Sorted(maps.Keys(s.files)) {
		for _, rel := range []string{"files", "definitions", "calls"} {
			out.Tables["coverage"] = append(out.Tables["coverage"], []any{p, rel, int64(1), int64(1), int64(0)})
		}
	}
	for _, name := range tables {
		switch name {
		case "snapshot":
			out.Tables[name] = [][]any{{int64(1), s.snapID, s.rootID}}
		case "files":
			for _, p := range slices.Sorted(maps.Keys(s.files)) {
				out.Tables[name] = append(out.Tables[name], []any{p, "go", s.digest(p)})
			}
		case "definitions":
			for _, id := range slices.Sorted(maps.Keys(s.defs)) {
				d := s.defs[id]
				out.Tables[name] = append(out.Tables[name], []any{d.id, d.name, d.qual, d.kind, d.path, int64(1), int64(1), "go"})
			}
		case "calls":
			for _, id := range slices.Sorted(maps.Keys(s.calls)) {
				c := s.calls[id]
				out.Tables[name] = append(out.Tables[name], []any{c.caller, c.callee, c.path, int64(4), int64(0), c.siteID, "def-run", c.calleeID, int64(14), "discard", "go"})
			}
		}
	}
	return out, nil
}

func (s *intentTestSource) Close() error { return nil }

func (s *intentTestSource) EditCapabilities(context.Context) ([][]any, error) {
	return [][]any{{"go", "func", "rename", "supported", nil}, {"go", "call", "retarget", "supported", nil}}, nil
}

func (s *intentTestSource) Preview(_ context.Context, in relation.Intent) (relation.Preview, error) {
	if in.SnapshotID != s.snapID {
		return relation.Preview{Reason: "stale_snapshot"}, nil
	}
	var hunks []relation.Hunk
	if in.Rename != nil {
		d, ok := s.defs[in.Rename.DefinitionID]
		if !ok {
			return relation.Preview{Reason: "no_target_matched"}, nil
		}
		raw, err := os.ReadFile(filepath.Join(s.rootDir, d.path))
		if err != nil {
			return relation.Preview{Reason: "missing_file"}, nil
		}
		dig := s.digest(d.path)
		if d.end > len(raw) || string(raw[d.start:d.end]) != d.name {
			return relation.Preview{Reason: "stale_source:" + d.path}, nil
		}
		hunks = append(hunks, relation.Hunk{
			Path: d.path, EvidenceID: d.id, Original: d.name, Replacement: in.Rename.NewName, Digest: dig, Start: d.start, End: d.end,
		})
		for _, c := range s.calls {
			if c.calleeID == d.id && c.path == d.path && c.end <= len(raw) && string(raw[c.start:c.end]) == d.name {
				hunks = append(hunks, relation.Hunk{
					Path: c.path, EvidenceID: c.siteID, Original: d.name, Replacement: in.Rename.NewName, Digest: dig, Start: c.start, End: c.end,
				})
			}
		}
	} else if len(in.Retarget) > 0 {
		for _, rt := range in.Retarget {
			c, ok := s.calls[rt.SiteID]
			rep, ok2 := s.defs[rt.ReplacementID]
			if !ok || !ok2 || c.calleeID != rt.ExpectedCalleeID {
				return relation.Preview{Reason: "no_target_matched"}, nil
			}
			raw, err := os.ReadFile(filepath.Join(s.rootDir, c.path))
			if err != nil {
				return relation.Preview{Reason: "missing_file"}, nil
			}
			if c.end > len(raw) || string(raw[c.start:c.end]) != c.callee {
				return relation.Preview{Reason: "stale_source:" + c.path}, nil
			}
			hunks = append(hunks, relation.Hunk{
				Path: c.path, EvidenceID: c.siteID, Original: c.callee, Replacement: rep.name, Digest: s.digest(c.path), Start: c.start, End: c.end,
			})
		}
	}
	slices.SortFunc(hunks, func(a, b relation.Hunk) int {
		if a.Path != b.Path {
			return strings.Compare(a.Path, b.Path)
		}
		return a.Start - b.Start
	})
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%v", in.PlanID, hunks)))
	return relation.Preview{Digest: hex.EncodeToString(sum[:]), Hunks: hunks}, nil
}

func (s *intentTestSource) applyHunks(_ context.Context, _ relation.Intent, p relation.Preview, bases []string, prepared func([]string) error) (int, bool, error) {
	if err := prepared(bases); err != nil {
		return 0, false, err
	}
	byFile := map[string][]relation.Hunk{}
	for _, h := range p.Hunks {
		byFile[h.Path] = append(byFile[h.Path], h)
	}
	committed := 0
	for _, rel := range slices.Sorted(maps.Keys(byFile)) {
		full := filepath.Join(s.rootDir, rel)
		raw, err := os.ReadFile(full)
		if err != nil {
			return committed, false, err
		}
		hs := byFile[rel]
		for i := len(hs) - 1; i >= 0; i-- {
			h := hs[i]
			if string(raw[h.Start:h.End]) != h.Original {
				return committed, false, ErrStale
			}
			raw = append(append(append([]byte(nil), raw[:h.Start]...), []byte(h.Replacement)...), raw[h.End:]...)
		}
		if err := os.WriteFile(full, raw, 0o600); err != nil {
			return committed, false, err
		}
		s.files[rel] = string(raw)
		committed++
	}
	return committed, false, nil
}

type stagedIntentHarness struct {
	dir     *Directory
	frame   *Frame
	entry   Entry
	broker  shell.Broker
	operand string
	src     *intentTestSource
	reviews *Reviews
	applies int
}

func newStagedIntentHarness(t *testing.T, publishHook func(Publish) Publish) *stagedIntentHarness {
	t.Helper()
	priv, mount := t.TempDir(), t.TempDir()
	reg := &stageRegistry{inv: Inventory{
		Scope: Scope{Project: "pw04", Session: "s1", Actor: "agent"},
		Roots: []Root{{ID: "root-a", Label: "app", Authority: "v1", Visible: true}},
	}}
	dir := NewDirectory(priv, nil)
	t.Cleanup(func() { _ = dir.Close() })
	frame, err := dir.Capture(t.Context(), reg, reg.inv.Scope)
	testutil.FailErr(t, "capture", err)
	entry := frame.Entries()[0]
	src := newIntentTestSource(t, entry.Key)
	broker, err := frame.StoredBroker(mount, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return src, src, nil
	})
	testutil.FailErr(t, "broker", err)
	h := &stagedIntentHarness{dir: dir, frame: frame, entry: entry, broker: broker, operand: filepath.Join(mount, entry.Name), src: src}
	lease, err := broker.Open(t.Context(), h.operand, false)
	testutil.FailErr(t, "materialize workspace", err)
	testutil.FailErr(t, "close initial lease", lease.Close())
	propose := func(ctx context.Context, in relation.Intent) (relation.Preview, []string, error) {
		p, err := src.Preview(ctx, in)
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
	pub := func(ctx context.Context, in relation.Intent, p relation.Preview, bases []string, prepared func([]string) error) (int, bool, error) {
		h.applies++
		return src.applyHunks(ctx, in, p, bases, prepared)
	}
	if publishHook != nil {
		pub = publishHook(pub)
	}
	reviews, err := frame.Reviews(entry.Key, &stageBudget{}, propose)
	testutil.FailErr(t, "reviews", err)
	reviews.WithPublish(pub)
	t.Cleanup(reviews.Close)
	h.reviews = reviews
	return h
}

type singleStageBroker struct {
	shell.Broker
	stage shell.Staging
}

func (b singleStageBroker) Open(ctx context.Context, operand string, readonly bool) (*shell.Lease, error) {
	if !readonly {
		return b.stage.Lease(ctx)
	}
	return b.Broker.Open(ctx, operand, true)
}

func (h *stagedIntentHarness) openStaged(t *testing.T, opID string) (*Stage, *shell.Reader) {
	t.Helper()
	st, err := h.broker.(shell.Stager).Stage(t.Context(), h.operand)
	testutil.FailErr(t, "stage", err)
	r, err := shell.OpenStaged(t.Context(), shell.Invocation{
		Args:        []string{h.operand},
		Broker:      singleStageBroker{Broker: h.broker, stage: st},
		Budget:      &stageBudget{},
		Origin:      relation.Origin{SessionID: "s1", Agent: "agent", Turn: 1},
		OperationID: opID,
		Previews:    h.reviews,
	})
	testutil.FailErr(t, "open staged", err)
	return st.(*Stage), r
}

func (h *stagedIntentHarness) runShell(t *testing.T, opID, sqlText string) (shell.Result, string, error) {
	t.Helper()
	var out bytes.Buffer
	res, err := shell.Run(t.Context(), shell.Invocation{
		Args:        []string{h.operand, sqlText},
		Broker:      h.broker,
		Budget:      &stageBudget{},
		Origin:      relation.Origin{SessionID: "s1", Agent: "agent", Turn: 1},
		OperationID: opID,
		Previews:    h.reviews,
		AdmitWrite:  func(context.Context, shell.Write) error { return nil },
		Stdout:      &out,
		Stderr:      io.Discard,
	})
	return res, out.String(), err
}

func TestStagedIntentsParity(t *testing.T) {
	const rename0 = "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'Renamed' FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'"
	// Shell route with preview=0
	sh := newStagedIntentHarness(t, nil)
	_, _, err := sh.runShell(t, "sh-ren0", rename0)
	testutil.FailErr(t, "shell rename preview=0", err)
	shBody, err := os.ReadFile(filepath.Join(sh.src.rootDir, "main.go"))
	testutil.FailErr(t, "read shell file", err)
	// Staged Python route with preview=0 (autocommit)
	py := newStagedIntentHarness(t, nil)
	st, r := py.openStaged(t, "py-ren0")
	mustRun(t, r, rename0)
	closeReader(t, r)
	changes, err := st.Changes()
	testutil.FailErr(t, "staged changes", err)
	testutil.FailErr(t, "close stage", st.Close())
	if !changes.Empty() {
		t.Fatalf("rename request must never enter staged changeset: %+v", changes)
	}
	pyBody, err := os.ReadFile(filepath.Join(py.src.rootDir, "main.go"))
	testutil.FailErr(t, "read python file", err)
	if string(pyBody) != string(shBody) || !strings.Contains(string(pyBody), "func Renamed()") {
		t.Fatalf("preview=0 parity mismatch:\nshell: %q\npython: %q", shBody, pyBody)
	}
	if sh.applies != 1 || py.applies != 1 {
		t.Fatalf("apply counts shell=%d python=%d, want 1/1", sh.applies, py.applies)
	}

	// Retarget with preview=1 then apply_requests on both routes.
	const retarget1 = "INSERT INTO retarget_requests(snapshot_id,site_id,expected_callee_id,replacement_id,preview) SELECT s.snapshot_id,c.site_id,c.callee_id,d.id,1 FROM calls c CROSS JOIN snapshot s CROSS JOIN definitions d WHERE d.name='Beta'"
	for _, mode := range []string{"shell", "python"} {
		h := newStagedIntentHarness(t, nil)
		if mode == "shell" {
			_, _, err := h.runShell(t, "rt1", retarget1)
			testutil.FailErr(t, "shell retarget preview=1", err)
		} else {
			st, r := h.openStaged(t, "rt1")
			mustRun(t, r, retarget1)
			closeReader(t, r)
			testutil.FailErr(t, "close stage", st.Close())
		}
		if h.applies != 0 {
			t.Fatalf("%s preview=1 unexpectedly applied (%d)", mode, h.applies)
		}
		plans, err := h.reviews.List(t.Context())
		testutil.FailErr(t, "list plans", err)
		if len(plans) != 1 || plans[0].State != "ready" || plans[0].Digest == "" {
			t.Fatalf("%s preview=1 plans = %+v", mode, plans)
		}
		applySQL := fmt.Sprintf("INSERT INTO apply_requests(plan_id,digest) VALUES('%s','%s')", plans[0].Intent.PlanID, plans[0].Digest)
		if mode == "shell" {
			_, _, err := h.runShell(t, "apply1", applySQL)
			testutil.FailErr(t, "shell apply_requests", err)
		} else {
			st, r := h.openStaged(t, "apply1")
			mustRun(t, r, applySQL)
			closeReader(t, r)
			ch, err := st.Changes()
			testutil.FailErr(t, "changes", err)
			testutil.FailErr(t, "close stage", st.Close())
			if !ch.Empty() {
				t.Fatalf("apply_requests entered staged changeset: %+v", ch)
			}
		}
		body, err := os.ReadFile(filepath.Join(h.src.rootDir, "main.go"))
		testutil.FailErr(t, "read retargeted file", err)
		if !strings.Contains(string(body), "func Run() { Beta() }") || h.applies != 1 {
			t.Fatalf("%s apply_requests did not apply retarget: %q applies=%d", mode, body, h.applies)
		}
	}
}

func TestStagedIntentsCommitBoundaryAndRollback(t *testing.T) {
	const rename = "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'Committed' FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'"
	h := newStagedIntentHarness(t, nil)
	st, r := h.openStaged(t, "tx-boundary")
	// Rollback discards the request completely.
	mustRun(t, r, "BEGIN")
	mustRun(t, r, rename)
	if h.applies != 0 {
		t.Fatal("rename applied before commit")
	}
	testutil.FailErr(t, "rollback", r.Rollback())
	if plans, err := h.reviews.List(t.Context()); err != nil || len(plans) != 0 || h.applies != 0 {
		t.Fatalf("rolled-back request persisted: plans=%+v applies=%d err=%v", plans, h.applies, err)
	}
	// Commit applies immediately before close; subsequent file read sees new contents.
	mustRun(t, r, "BEGIN")
	mustRun(t, r, rename)
	if h.applies != 0 {
		t.Fatal("rename applied before commit()")
	}
	testutil.FailErr(t, "commit", r.Commit())
	body, err := os.ReadFile(filepath.Join(h.src.rootDir, "main.go"))
	testutil.FailErr(t, "read after commit", err)
	if !strings.Contains(string(body), "func Committed()") || h.applies != 1 {
		t.Fatalf("file after commit() = %q applies=%d", body, h.applies)
	}
	// Unclean settlement (abandon stage without publishing) leaves committed request applied.
	closeReader(t, r)
	testutil.FailErr(t, "discard stage", st.Close())
	after, err := os.ReadFile(filepath.Join(h.src.rootDir, "main.go"))
	testutil.FailErr(t, "read after discard", err)
	if string(after) != string(body) {
		t.Fatalf("unclean settlement undid committed request: %q", after)
	}
}

func TestStagedIntentsCrashRecoveryBothDirections(t *testing.T) {
	// Multi-row INSERT produces two distinct PlanIDs and applies both.
	h := newStagedIntentHarness(t, nil)
	st, r := h.openStaged(t, "multi-row")
	mustRun(t, r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,d.name || '2' FROM definitions d CROSS JOIN snapshot s ORDER BY d.id")
	closeReader(t, r)
	testutil.FailErr(t, "close stage", st.Close())
	plans, err := h.reviews.List(t.Context())
	testutil.FailErr(t, "list multi-row plans", err)
	if len(plans) != 2 || plans[0].Intent.PlanID == plans[1].Intent.PlanID || h.applies != 2 {
		t.Fatalf("multi-row identity failed: plans=%d applies=%d", len(plans), h.applies)
	}

	// Crash after durable intent before apply -> retry applies once.
	// Crash after apply before result returns -> retry is idempotent (applies once).
	h1 := newStagedIntentHarness(t, nil)
	in := relation.Intent{
		Origin: relation.Origin{SessionID: "s1", Agent: "agent", Turn: 1},
		RootID: h1.entry.Key, OperationID: "crash-1", SnapshotID: h1.src.snapID,
		Ordinal: 1, Statement: 1, Row: 1,
		Rename: &relation.Rename{DefinitionID: "def-alpha", NewName: "AfterCrash"},
	}
	id, _, err := in.Outbox()
	testutil.FailErr(t, "outbox", err)
	in.PlanID = id
	// Pre-populate durable ready state (simulating crash after plan built, before apply).
	h1.reviews.publish = nil
	testutil.FailErr(t, "enqueue durable ready", h1.reviews.Enqueue(t.Context(), in))
	if h1.applies != 0 {
		t.Fatalf("expected 0 applies before recovery, got %d", h1.applies)
	}
	// Restore publisher and retry Enqueue -> completes apply exactly once.
	h1.reviews.WithPublish(func(ctx context.Context, intent relation.Intent, p relation.Preview, bases []string, prepared func([]string) error) (int, bool, error) {
		h1.applies++
		return h1.src.applyHunks(ctx, intent, p, bases, prepared)
	})
	testutil.FailErr(t, "recovery retry 1 (before apply crash)", h1.reviews.Enqueue(t.Context(), in))
	// Second retry (simulating crash after apply before result returned) -> idempotent, still 1 apply.
	testutil.FailErr(t, "recovery retry 2 (after apply crash)", h1.reviews.Enqueue(t.Context(), in))
	if h1.applies != 1 {
		t.Fatalf("crash recovery applied %d times, want 1", h1.applies)
	}
}

func TestStagedIntentsMovedSourceYieldsStalePlan(t *testing.T) {
	h := newStagedIntentHarness(t, nil)
	st, r := h.openStaged(t, "moved-src")
	mustRun(t, r, "BEGIN")
	mustRun(t, r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'ShouldNotApply' FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'")
	// Move source on disk before commit: rename old Alpha to MovedAlpha and add a brand-new Alpha.
	moved := "package app\nfunc MovedAlpha() {}\nfunc Beta() {}\nfunc Alpha() {}\nfunc Run() { MovedAlpha() }\n"
	h.src.setFile(t, "main.go", moved)
	h.src.snapID = "snap-v2"
	err := r.Commit()
	if err == nil || shell.Kind(err) != shell.Admission {
		t.Fatalf("moved source commit err = %v (kind=%s), want admission refusal", err, shell.Kind(err))
	}
	closeReader(t, r)
	testutil.FailErr(t, "close stage", st.Close())
	plans, err := h.reviews.List(t.Context())
	testutil.FailErr(t, "list stale plans", err)
	if len(plans) != 1 || plans[0].State != "refused" || !strings.Contains(plans[0].Reason, "main.go") {
		t.Fatalf("stale plan must name moved source main.go: %+v", plans)
	}
	after, err := os.ReadFile(filepath.Join(h.src.rootDir, "main.go"))
	testutil.FailErr(t, "read file", err)
	if string(after) != moved || h.applies != 0 {
		t.Fatalf("moved source was mutated: %q applies=%d", after, h.applies)
	}
}

func TestStagedIntentsTriggerAndUnmatchedRefusal(t *testing.T) {
	h := newStagedIntentHarness(t, nil)
	st, r := h.openStaged(t, "refusals")
	mustRun(t, r, "CREATE TABLE notes(k INTEGER PRIMARY KEY)")
	if _, err := run(r, "CREATE TRIGGER tr AFTER INSERT ON notes BEGIN INSERT INTO rename_requests(snapshot_id,definition_id,new_name) VALUES('snap-v1','def-alpha','Bad'); END"); err == nil {
		t.Fatal("trigger creating request must be refused")
	}
	if _, err := run(r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'None' FROM definitions d CROSS JOIN snapshot s WHERE d.name='Missing'"); err == nil || shell.Kind(err) != shell.Admission {
		t.Fatalf("unmatched request err = %v, want admission refusal", err)
	}
	closeReader(t, r)
	testutil.FailErr(t, "close stage", st.Close())
}

func TestStagedIntentsFailureSemantics(t *testing.T) {
	// 1. Same-snapshot file digest drift yields stale_source:<path> refusal and replays as refused.
	h := newStagedIntentHarness(t, nil)
	st, r := h.openStaged(t, "digest-drift")
	mustRun(t, r, "BEGIN")
	mustRun(t, r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'Drifted' FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'")
	drifted := "package app\nfunc Alpha() {}\nfunc Run() { Alpha() }\n// drifted\n"
	h.src.setFile(t, "main.go", drifted)
	if err := r.Commit(); err == nil || shell.Kind(err) != shell.Admission {
		t.Fatalf("digest drift commit err = %v, want admission refusal", err)
	}
	closeReader(t, r)
	testutil.FailErr(t, "close stage", st.Close())
	plans, err := h.reviews.List(t.Context())
	testutil.FailErr(t, "list drifted plans", err)
	if len(plans) != 1 || plans[0].State != "refused" || plans[0].Reason != "stale_source:main.go" {
		t.Fatalf("drifted plan = %+v, want refused stale_source:main.go", plans)
	}
	if err := h.reviews.Enqueue(t.Context(), plans[0].Intent); err == nil || shell.Kind(err) != shell.Admission {
		t.Fatalf("replayed refused intent err = %v, want admission refusal", err)
	}

	// 2. apply_requests with mismatched digest raises IntentOutcomeError; missing publisher refuses apply_unavailable.
	h2 := newStagedIntentHarness(t, nil)
	st2, r2 := h2.openStaged(t, "apply-fail")
	mustRun(t, r2, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT s.snapshot_id,d.id,'Previewed',1 FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'")
	plans2, err := h2.reviews.List(t.Context())
	testutil.FailErr(t, "list preview plans", err)
	if len(plans2) != 1 || plans2[0].State != "ready" {
		t.Fatalf("preview plans = %+v", plans2)
	}
	if _, err := run(r2, fmt.Sprintf("INSERT INTO apply_requests(plan_id,digest) VALUES('%s','wrong-digest')", plans2[0].Intent.PlanID)); err == nil || shell.Kind(err) != shell.Admission {
		t.Fatalf("wrong digest apply_requests err = %v, want admission refusal", err)
	}
	h2.reviews.publish = nil
	if _, err := run(r2, fmt.Sprintf("INSERT INTO apply_requests(plan_id,digest) VALUES('%s','%s')", plans2[0].Intent.PlanID, plans2[0].Digest)); err == nil || shell.Kind(err) != shell.Admission {
		t.Fatalf("unavailable publisher apply_requests err = %v, want admission refusal", err)
	}
	closeReader(t, r2)
	testutil.FailErr(t, "close stage", st2.Close())
}
