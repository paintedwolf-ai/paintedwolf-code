package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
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
	loadErr error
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
	if s.loadErr != nil {
		return relation.Snapshot{}, s.loadErr
	}
	out := relation.Snapshot{ID: s.snapID, Tables: map[string][][]any{}}
	for _, p := range slices.Sorted(maps.Keys(s.files)) {
		for _, rel := range []string{"files", "definitions", "calls"} {
			out.Tables["coverage"] = append(out.Tables["coverage"], []any{p, rel, int64(1), int64(1), int64(0)})
		}
	}
	for _, name := range tables {
		switch name {
		case "snapshot":
			out.Tables[name] = [][]any{{int64(1), s.snapID, s.rootID, nil, int64(0)}}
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
	var moved []string
	for _, p := range slices.Sorted(maps.Keys(in.SourceDigests)) {
		if want := in.SourceDigests[p]; want == "" || s.digest(p) != want {
			moved = append(moved, p)
		}
	}
	if len(moved) > 0 {
		return relation.Preview{Reason: relation.ReasonStaleSnapshot, MovedSources: moved}, nil
	}
	var hunks []relation.Hunk
	for _, rn := range in.Rename {
		d, ok := s.defs[rn.DefinitionID]
		if !ok {
			return relation.Preview{Reason: "no_target_matched"}, nil
		}
		raw, err := os.ReadFile(filepath.Join(s.rootDir, d.path))
		if err != nil {
			return relation.Preview{Reason: "missing_file"}, nil
		}
		dig := s.digest(d.path)
		if d.end > len(raw) || string(raw[d.start:d.end]) != d.name {
			return relation.Preview{Reason: relation.ReviewReason("stale_source:" + d.path)}, nil
		}
		hunks = append(hunks, relation.Hunk{
			Path: d.path, EvidenceID: d.id, Original: d.name, Replacement: rn.NewName, Digest: dig, Start: d.start, End: d.end,
		})
		for _, c := range s.calls {
			if c.calleeID == d.id && c.path == d.path && c.end <= len(raw) && string(raw[c.start:c.end]) == d.name {
				hunks = append(hunks, relation.Hunk{
					Path: c.path, EvidenceID: c.siteID, Original: d.name, Replacement: rn.NewName, Digest: dig, Start: c.start, End: c.end,
				})
			}
		}
	}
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
			return relation.Preview{Reason: relation.ReviewReason("stale_source:" + c.path)}, nil
		}
		hunks = append(hunks, relation.Hunk{
			Path: c.path, EvidenceID: c.siteID, Original: c.callee, Replacement: rep.name, Digest: s.digest(c.path), Start: c.start, End: c.end,
		})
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

func (s *intentTestSource) applyHunks(_ context.Context, _ relation.Intent, p relation.Preview, bases []string, prepared func([]string) error) ([]FileResult, error) {
	if err := prepared(bases); err != nil {
		return nil, err
	}
	byFile := map[string][]relation.Hunk{}
	for _, h := range p.Hunks {
		byFile[h.Path] = append(byFile[h.Path], h)
	}
	files := slices.Sorted(maps.Keys(byFile))
	results := make([]FileResult, len(files))
	for i, rel := range files {
		full := filepath.Join(s.rootDir, rel)
		raw, err := os.ReadFile(full)
		if err != nil {
			results[i] = FileNotSaved
			return results, err
		}
		hs := byFile[rel]
		for j := len(hs) - 1; j >= 0; j-- {
			h := hs[j]
			if string(raw[h.Start:h.End]) != h.Original {
				results[i] = FileNotSaved
				return results, ErrSourceChanged
			}
			raw = append(append(append([]byte(nil), raw[:h.Start]...), []byte(h.Replacement)...), raw[h.End:]...)
		}
		if err := os.WriteFile(full, raw, 0o600); err != nil {
			results[i] = FileUnknown
			return results, err
		}
		s.files[rel] = string(raw)
		results[i] = FileSaved
	}
	return results, nil
}

func enqueueOne(ctx context.Context, r *Reviews, in relation.Intent) error {
	return r.Enqueue(ctx, []relation.Intent{in})[in.PlanID]
}

type stagedIntentHarness struct {
	priv, mount string
	reg         *stageRegistry
	dir         *Directory
	frame       *Frame
	entry       Entry
	broker      shell.Broker
	operand     string
	src         *intentTestSource
	reviews     *Reviews
	propose     Propose
	pub         Publish
	observed    map[string]bool
	applies     int
}

func (h *stagedIntentHarness) reopen(t *testing.T, withPublish bool) {
	t.Helper()
	if h.reviews != nil {
		h.reviews.Close()
	}
	if h.dir != nil {
		testutil.FailErr(t, "close prior dir", h.dir.Close())
	}
	dir := NewDirectory(h.priv, nil)
	frame, err := dir.Capture(t.Context(), h.reg, h.reg.inv.Scope)
	testutil.FailErr(t, "reopen capture", err)
	entry := frame.Entries()[0]
	broker, err := frame.StoredBroker(h.mount, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return h.src, h.src, nil
	})
	testutil.FailErr(t, "reopen broker", err)
	lease, err := broker.Open(t.Context(), h.operand, false)
	testutil.FailErr(t, "reopen materialize ledger", err)
	testutil.FailErr(t, "reopen close lease", lease.Close())
	reviews, err := frame.Reviews(entry.Key, &stageBudget{}, h.propose)
	testutil.FailErr(t, "reopen reviews", err)
	reviews.WithObserve(func(_ context.Context, journalID string) (bool, bool) {
		return h.observed[journalID], true
	})
	if withPublish {
		reviews.WithPublish(h.pub)
	}
	h.dir, h.frame, h.entry, h.broker, h.reviews = dir, frame, entry, broker, reviews
}

func newStagedIntentHarness(t *testing.T, publishHook func(Publish) Publish) *stagedIntentHarness {
	t.Helper()
	priv, mount := t.TempDir(), t.TempDir()
	reg := &stageRegistry{inv: Inventory{
		Scope: Scope{Project: "pw04", Session: "s1", Actor: "agent"},
		Roots: []Root{{ID: "root-a", Label: "app", Authority: "v1", Visible: true}},
	}}
	dir := NewDirectory(priv, nil)
	frame, err := dir.Capture(t.Context(), reg, reg.inv.Scope)
	testutil.FailErr(t, "capture", err)
	entry := frame.Entries()[0]
	src := newIntentTestSource(t, entry.Key)
	broker, err := frame.StoredBroker(mount, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return src, src, nil
	})
	testutil.FailErr(t, "broker", err)
	h := &stagedIntentHarness{
		priv: priv, mount: mount, reg: reg, dir: dir, frame: frame, entry: entry,
		broker: broker, operand: filepath.Join(mount, entry.Name), src: src,
		observed: map[string]bool{},
	}
	t.Cleanup(func() {
		if h.reviews != nil {
			h.reviews.Close()
		}
		if h.dir != nil {
			_ = h.dir.Close()
		}
	})
	lease, err := broker.Open(t.Context(), h.operand, false)
	testutil.FailErr(t, "materialize workspace", err)
	testutil.FailErr(t, "close initial lease", lease.Close())
	h.propose = func(ctx context.Context, in relation.Intent) (relation.Preview, []string, error) {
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
	h.pub = func(ctx context.Context, in relation.Intent, p relation.Preview, bases []string, prepared func([]string) error) ([]FileResult, error) {
		h.applies++
		results, err := src.applyHunks(ctx, in, p, bases, prepared)
		if err == nil && len(results) == len(bases) {
			for _, b := range bases {
				h.observed[b] = true
			}
		}
		return results, err
	}
	if publishHook != nil {
		h.pub = publishHook(h.pub)
	}
	reviews, err := frame.Reviews(entry.Key, &stageBudget{}, h.propose)
	testutil.FailErr(t, "reviews", err)
	reviews.WithPublish(h.pub).WithObserve(func(_ context.Context, journalID string) (bool, bool) {
		return h.observed[journalID], true
	})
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
		// A plan with two targets is read back as two rows. It applies once.
		applySQL := fmt.Sprintf("INSERT INTO apply_requests(plan_id,digest) VALUES('%[1]s','%[2]s'),('%[1]s','%[2]s')", plans[0].Intent.PlanID, plans[0].Digest)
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
	// 1. A multi-row INSERT is one plan with two targets, applied once.
	h := newStagedIntentHarness(t, nil)
	st, r := h.openStaged(t, "multi-row")
	mustRun(t, r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,d.name || '2' FROM definitions d CROSS JOIN snapshot s ORDER BY d.id")
	closeReader(t, r)
	testutil.FailErr(t, "close stage", st.Close())
	plans, err := h.reviews.List(t.Context())
	testutil.FailErr(t, "list multi-row plans", err)
	if len(plans) != 1 || plans[0].State != "applied" || !slices.Equal(plans[0].Intent.Targets(), []string{"def-alpha", "def-beta"}) || h.applies != 1 {
		t.Fatalf("one statement became %+v with %d applications", plans, h.applies)
	}

	// 2. Durable restart before plan creation (pending intent persisted, no apply yet).
	// Production discovers and finishes via writable reopen (SELECT 1) with ZERO caller resubmission.
	h1 := newStagedIntentHarness(t, nil)
	in := relation.Intent{
		Origin: relation.Origin{SessionID: "s1", Agent: "agent", Turn: 1},
		RootID: h1.entry.Key, OperationID: "crash-before-plan", SnapshotID: h1.src.snapID,
		SourceDigests: map[string]string{"main.go": h1.src.digest("main.go")},
		Rename:        []relation.Rename{{DefinitionID: "def-alpha", NewName: "AfterCrash"}},
	}
	id, _, err := in.Outbox()
	testutil.FailErr(t, "outbox", err)
	in.PlanID = id
	testutil.FailErr(t, "persist pending before crash", h1.reviews.queue(t.Context(), []relation.Intent{in}, map[string]ReviewState{}))
	h1.reopen(t, true) // full durable restart on fresh Directory/Reviews
	_, _, err = h1.runShell(t, "reopen-discover-pending", "SELECT 1")
	testutil.FailErr(t, "production reopen discovers pending", err)
	if h1.applies != 1 {
		t.Fatalf("pending recovery applied %d times, want 1", h1.applies)
	}
	// Identical replay after another restart is a no-op with original disposition.
	h1.reopen(t, true)
	testutil.FailErr(t, "identical replay after restart", enqueueOne(t.Context(), h1.reviews, in))
	if h1.applies != 1 {
		t.Fatalf("identical replay applied %d times, want 1", h1.applies)
	}

	// 3. Durable restart after effect landed on disk before acknowledgement,
	// including an abandoned Python stage: production reopen discovers & reconciles
	// without caller resubmission or live stage.
	h2 := newStagedIntentHarness(t, func(base Publish) Publish {
		return func(ctx context.Context, intent relation.Intent, p relation.Preview, bases []string, prepared func([]string) error) ([]FileResult, error) {
			results, err := base(ctx, intent, p, bases, prepared)
			if err == nil && len(results) == len(bases) {
				panic("simulated crash after effect before ack")
			}
			return results, err
		}
	})
	st2, r2 := h2.openStaged(t, "crash-after-effect")
	mustRun(t, r2, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT s.snapshot_id,d.id,'LandedBeforeCrash',1 FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'")
	closeReader(t, r2)
	testutil.FailErr(t, "abandon stage", st2.Close())
	readyPlans, err := h2.reviews.List(t.Context())
	testutil.FailErr(t, "list ready plan", err)
	if len(readyPlans) != 1 || readyPlans[0].State != "ready" {
		t.Fatalf("expected ready plan, got %+v", readyPlans)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected simulated crash panic")
			}
		}()
		_, _ = h2.reviews.Decide(t.Context(), readyPlans[0].Intent.PlanID, readyPlans[0].Digest, true, h2.pub)
	}()
	if h2.applies != 1 {
		t.Fatalf("effect should have landed once before crash, got %d", h2.applies)
	}
	h2.pub = func(ctx context.Context, intent relation.Intent, p relation.Preview, bases []string, prepared func([]string) error) ([]FileResult, error) {
		h2.applies++
		return h2.src.applyHunks(ctx, intent, p, bases, prepared)
	}
	h2.reopen(t, true)
	stuck, err := h2.reviews.List(t.Context())
	testutil.FailErr(t, "list applying plan", err)
	if len(stuck) != 1 || stuck[0].State != "applying" {
		t.Fatalf("expected durable applying state after crash, got %+v", stuck)
	}
	// Production reopen (SELECT 1) discovers and reconciles without caller resubmission or replay.
	_, _, err = h2.runShell(t, "reopen-reconcile", "SELECT 1")
	testutil.FailErr(t, "production reopen reconciles applying", err)
	if h2.applies != 1 {
		t.Fatalf("post-effect recovery re-applied (%d), want 1", h2.applies)
	}
	settled, err := h2.reviews.List(t.Context())
	testutil.FailErr(t, "list settled", err)
	if len(settled) != 1 || settled[0].State != "applied" {
		t.Fatalf("reconciled plan = %+v, want applied", settled)
	}

	// 4. apply_requests atomic claim cut point (applying with no JournalIDs yet),
	// contender refusal, failed receipt save recovery, supersession, and identical replay.
	h3 := newStagedIntentHarness(t, nil)
	st3, r3 := h3.openStaged(t, "apply-idemp")
	mustRun(t, r3, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT s.snapshot_id,d.id,'Superseded',1 FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'")
	p1List, err := h3.reviews.List(t.Context())
	testutil.FailErr(t, "list p1", err)
	p1 := p1List[0]
	mustRun(t, r3, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT s.snapshot_id,d.id,'Winner',1 FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'")
	p2List, err := h3.reviews.List(t.Context())
	testutil.FailErr(t, "list p2", err)
	p2 := p2List[0]
	// Applying superseded p1 must be refused.
	if _, err := run(r3, fmt.Sprintf("INSERT INTO apply_requests(plan_id,digest) VALUES('%s','%s')", p1.Intent.PlanID, p1.Digest)); err == nil || shell.Kind(err) != shell.EditRequestRefused {
		t.Fatalf("superseded apply_requests err = %v, want admission refusal", err)
	}
	closeReader(t, r3)
	testutil.FailErr(t, "close stage", st3.Close())
	// A1 claims p2, so both are applying and p2 names no journal, and stops before it publishes.
	applyA1 := relation.Intent{
		Origin: relation.Origin{SessionID: "s1", Agent: "agent", Turn: 1},
		RootID: h3.entry.Key, OperationID: "apply-a1",
		Apply: &relation.Apply{PlanID: p2.Intent.PlanID, Digest: p2.Digest},
	}
	a1ID, _, err := applyA1.Outbox()
	testutil.FailErr(t, "a1 outbox", err)
	applyA1.PlanID = a1ID
	claim, err := h3.reviews.claimApply(t.Context(), applyA1)
	testutil.FailErr(t, "atomic claim A1", err)
	if claim.kind != applyRunClaimed || claim.target.ClaimedBy != a1ID {
		t.Fatalf("unexpected claim %+v", claim)
	}
	// Contender A2 observing the same target while A1 holds the claim must be refused.
	applyA2 := applyA1
	applyA2.OperationID = "apply-a2"
	a2ID, _, err := applyA2.Outbox()
	testutil.FailErr(t, "a2 outbox", err)
	applyA2.PlanID = a2ID
	if err := enqueueOne(t.Context(), h3.reviews, applyA2); err == nil || shell.Kind(err) != shell.EditRequestRefused {
		t.Fatalf("contender A2 while A1 claimed must be refused: %v", err)
	}
	// Restart and let production reopen discover & resume demonstrably unstarted A1/p2 with ZERO caller resubmission!
	h3.reopen(t, true)
	_, _, err = h3.runShell(t, "reopen-resume-apply", "SELECT 1")
	testutil.FailErr(t, "production reopen resumes unstarted apply_requests", err)
	if h3.applies != 1 {
		t.Fatalf("resumed apply_requests applied %d times, want 1", h3.applies)
	}
	// Identical replay of A1 after restart succeeds without re-applying.
	h3.reopen(t, true)
	testutil.FailErr(t, "replay A1", enqueueOne(t.Context(), h3.reviews, applyA1))
	if h3.applies != 1 {
		t.Fatalf("apply_requests replay applied %d times, want 1", h3.applies)
	}
	// Independent request A3 against already-settled p2 must be refused.
	applyA3 := applyA1
	applyA3.OperationID = "apply-a3"
	a3ID, _, err := applyA3.Outbox()
	testutil.FailErr(t, "a3 outbox", err)
	applyA3.PlanID = a3ID
	if err := enqueueOne(t.Context(), h3.reviews, applyA3); err == nil || shell.Kind(err) != shell.EditRequestRefused {
		t.Fatalf("independent apply against settled plan err = %v, want admission refusal", err)
	}
}

func TestStagedIntentsMovedSourceYieldsStalePlan(t *testing.T) {
	h := newStagedIntentHarness(t, nil)
	st, r := h.openStaged(t, "moved-src")
	mustRun(t, r, "BEGIN")
	mustRun(t, r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'ShouldNotApply' FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'")
	// Move ONLY main.go on disk before commit: rename old Alpha to MovedAlpha
	// and add a brand-new namesake Alpha, leaving beta.go untouched.
	moved := "package app\nfunc MovedAlpha() {}\nfunc Alpha() {}\nfunc Run() { MovedAlpha() }\n"
	h.src.setFile(t, "main.go", moved)
	h.src.snapID = "snap-v2"
	err := r.Commit()
	var outcome *shell.IntentOutcomeError
	if !errors.As(err, &outcome) || shell.Kind(err) != shell.EditRequestRefused {
		t.Fatalf("moved source commit err = %v (kind=%s), want a refused edit request", err, shell.Kind(err))
	}
	if !slices.Equal(outcome.MovedSources, []string{"main.go"}) {
		t.Fatalf("outcome.MovedSources = %v, want [main.go]", outcome.MovedSources)
	}
	closeReader(t, r)
	testutil.FailErr(t, "close stage", st.Close())
	plans, err := h.reviews.List(t.Context())
	testutil.FailErr(t, "list stale plans", err)
	if len(plans) != 1 || plans[0].State != "refused" || !slices.Equal(plans[0].MovedSources, []string{"main.go"}) || plans[0].Intent.PlanID != outcome.PlanID {
		t.Fatalf("stale plan must preserve PlanID and structured MovedSources=[main.go]: %+v", plans)
	}
	after, err := os.ReadFile(filepath.Join(h.src.rootDir, "main.go"))
	testutil.FailErr(t, "read file", err)
	if string(after) != moved || h.applies != 0 {
		t.Fatalf("moved source was mutated: %q applies=%d", after, h.applies)
	}

	// Move ONLY main.go (including namesake replacement) BETWEEN preview=1 and explicit apply_requests:
	// MovedSources must be preserved in plan, apply receipt, error, and identical replay.
	h2 := newStagedIntentHarness(t, nil)
	st2, r2 := h2.openStaged(t, "moved-between-preview-apply")
	mustRun(t, r2, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT s.snapshot_id,d.id,'ShouldNotApply',1 FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'")
	closeReader(t, r2)
	testutil.FailErr(t, "close stage", st2.Close())
	ready, err := h2.reviews.List(t.Context())
	testutil.FailErr(t, "list ready", err)
	if len(ready) != 1 || ready[0].State != "ready" {
		t.Fatalf("expected ready plan, got %+v", ready)
	}
	h2.src.setFile(t, "main.go", moved)
	h2.src.snapID = "snap-v2"
	applyIn := relation.Intent{
		Origin: relation.Origin{SessionID: "s1", Agent: "agent", Turn: 1},
		RootID: h2.entry.Key, OperationID: "apply-moved",
		Apply: &relation.Apply{PlanID: ready[0].Intent.PlanID, Digest: ready[0].Digest},
	}
	applyID, _, err := applyIn.Outbox()
	testutil.FailErr(t, "apply outbox", err)
	applyIn.PlanID = applyID
	applyErr := enqueueOne(t.Context(), h2.reviews, applyIn)
	var applyOut *shell.IntentOutcomeError
	if !errors.As(applyErr, &applyOut) || applyOut.State != "failed" || !slices.Equal(applyOut.MovedSources, []string{"main.go"}) {
		t.Fatalf("apply after move err = %v, want failed with MovedSources=[main.go]", applyErr)
	}
	// Plan itself preserves MovedSources=[main.go].
	failedPlans, err := h2.reviews.List(t.Context())
	testutil.FailErr(t, "list failed plan", err)
	if len(failedPlans) != 1 || failedPlans[0].State != "failed" || !slices.Equal(failedPlans[0].MovedSources, []string{"main.go"}) {
		t.Fatalf("plan lost MovedSources after Decide revalidation: %+v", failedPlans)
	}
	// Identical replay of applyIn after restart preserves MovedSources=[main.go].
	h2.reopen(t, true)
	replayErr := enqueueOne(t.Context(), h2.reviews, applyIn)
	var replayOut *shell.IntentOutcomeError
	if !errors.As(replayErr, &replayOut) || replayOut.State != "failed" || !slices.Equal(replayOut.MovedSources, []string{"main.go"}) {
		t.Fatalf("replayed apply err = %v, want failed with MovedSources=[main.go]", replayErr)
	}
}

func TestStagedIntentsTriggerAndUnmatchedRefusal(t *testing.T) {
	h := newStagedIntentHarness(t, nil)
	st, r := h.openStaged(t, "refusals")
	mustRun(t, r, "CREATE TABLE notes(k INTEGER PRIMARY KEY)")
	mustRun(t, r, "CREATE TRIGGER tr AFTER INSERT ON notes BEGIN INSERT INTO rename_requests(snapshot_id,definition_id,new_name) VALUES('snap-v1','def-alpha','Bad'); END")
	if _, err := run(r, "INSERT INTO notes VALUES(1)"); err == nil {
		t.Fatal("a trigger made a request")
	}
	mustRun(t, r, "DROP TRIGGER tr")
	if _, err := run(r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'None' FROM definitions d CROSS JOIN snapshot s WHERE d.name='Missing'"); err == nil || shell.Kind(err) != shell.EditRequestRefused {
		t.Fatalf("unmatched request err = %v, want a refused request", err)
	}
	closeReader(t, r)
	testutil.FailErr(t, "close stage", st.Close())
}

func TestStagedIntentsFailureSemantics(t *testing.T) {
	// 1. Default request (preview=0) with no publisher is refused at execute AND directly in Enqueue.
	hNoPub := newStagedIntentHarness(t, nil)
	hNoPub.reviews.publish = nil
	stNoPub, rNoPub := hNoPub.openStaged(t, "no-pub")
	if _, err := run(rNoPub, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'NoPub' FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'"); err == nil || shell.Kind(err) != shell.Admission {
		t.Fatalf("default request without publisher must fail at execute: %v", err)
	}
	closeReader(t, rNoPub)
	testutil.FailErr(t, "close stage", stNoPub.Close())
	direct := relation.Intent{
		Origin: relation.Origin{SessionID: "s1", Agent: "agent", Turn: 1},
		RootID: hNoPub.entry.Key, OperationID: "direct-no-pub", SnapshotID: hNoPub.src.snapID,
		Rename: []relation.Rename{{DefinitionID: "def-alpha", NewName: "NoPub"}},
	}
	directID, _, err := direct.Outbox()
	testutil.FailErr(t, "direct outbox", err)
	direct.PlanID = directID
	if err := enqueueOne(t.Context(), hNoPub.reviews, direct); err == nil || shell.Kind(err) != shell.EditRequestRefused {
		t.Fatalf("Reviews.Enqueue must refuse default request with nil publisher: %v", err)
	}

	// 2. Same-snapshot file digest drift yields structured MovedSources=[main.go] and replays as refused.
	h := newStagedIntentHarness(t, nil)
	st, r := h.openStaged(t, "digest-drift")
	mustRun(t, r, "BEGIN")
	mustRun(t, r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'Drifted' FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'")
	drifted := "package app\nfunc Alpha() {}\nfunc Run() { Alpha() }\n// drifted\n"
	h.src.setFile(t, "main.go", drifted)
	if err := r.Commit(); err == nil || shell.Kind(err) != shell.EditRequestRefused {
		t.Fatalf("digest drift commit err = %v, want admission refusal", err)
	}
	closeReader(t, r)
	testutil.FailErr(t, "close stage", st.Close())
	plans, err := h.reviews.List(t.Context())
	testutil.FailErr(t, "list drifted plans", err)
	if len(plans) != 1 || plans[0].State != "refused" || !slices.Equal(plans[0].MovedSources, []string{"main.go"}) {
		t.Fatalf("drifted plan = %+v, want refused MovedSources=[main.go]", plans)
	}
	if err := enqueueOne(t.Context(), h.reviews, plans[0].Intent); err == nil || shell.Kind(err) != shell.EditRequestRefused {
		t.Fatalf("replayed refused intent err = %v, want admission refusal", err)
	}

	// 3. Partial and failed publication outcomes surface typed IntentOutcomeError at commit().
	for _, mode := range []string{"partial", "failed"} {
		hp := newStagedIntentHarness(t, func(Publish) Publish {
			return func(_ context.Context, _ relation.Intent, _ relation.Preview, bases []string, prepared func([]string) error) ([]FileResult, error) {
				_ = prepared(bases)
				if mode == "partial" {
					return slices.Repeat([]FileResult{FileUnknown}, len(bases)), errors.New("partial write")
				}
				return nil, ErrSourceChanged
			}
		})
		stp, rp := hp.openStaged(t, "outcome-"+mode)
		mustRun(t, rp, "BEGIN")
		mustRun(t, rp, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'Out' FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'")
		err := rp.Commit()
		var out *shell.IntentOutcomeError
		wantKind := shell.EditRequestRefused
		wantState := mode
		if mode == "partial" {
			wantKind = shell.Uncertain
			wantState = string(ReviewUnconfirmed)
		}
		if !errors.As(err, &out) || out.State != wantState || shell.Kind(err) != wantKind {
			t.Fatalf("%s commit err = %v (kind=%s), want state=%s kind=%s", mode, err, shell.Kind(err), wantState, wantKind)
		}
		closeReader(t, rp)
		testutil.FailErr(t, "close stage", stp.Close())
	}

	// 4. apply_requests with mismatched digest raises IntentOutcomeError; missing publisher refuses at execute.
	h2 := newStagedIntentHarness(t, nil)
	st2, r2 := h2.openStaged(t, "apply-fail")
	mustRun(t, r2, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT s.snapshot_id,d.id,'Previewed',1 FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'")
	plans2, err := h2.reviews.List(t.Context())
	testutil.FailErr(t, "list preview plans", err)
	if len(plans2) != 1 || plans2[0].State != "ready" {
		t.Fatalf("preview plans = %+v", plans2)
	}
	if _, err := run(r2, fmt.Sprintf("INSERT INTO apply_requests(plan_id,digest) VALUES('%s','wrong-digest')", plans2[0].Intent.PlanID)); err == nil || shell.Kind(err) != shell.EditRequestRefused {
		t.Fatalf("wrong digest apply_requests err = %v, want a refused edit request", err)
	}
	h2.reviews.publish = nil
	if _, err := run(r2, fmt.Sprintf("INSERT INTO apply_requests(plan_id,digest) VALUES('%s','%s')", plans2[0].Intent.PlanID, plans2[0].Digest)); err == nil || shell.Kind(err) != shell.Admission {
		t.Fatalf("unavailable publisher apply_requests err = %v, want admission refusal", err)
	}
	closeReader(t, r2)
	testutil.FailErr(t, "close stage", st2.Close())
}

func TestStagedIntentsApplyReconcileAndReceiptSync(t *testing.T) {
	// 1. Crash after apply_requests claimed P and recorded JournalIDs (effects started,
	// receipt not yet finalized): RecoverPending reconciles without replaying publish.
	h := newStagedIntentHarness(t, nil)
	st, r := h.openStaged(t, "reconcile-preview")
	mustRun(t, r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT s.snapshot_id,d.id,'Reconciled',1 FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'")
	closeReader(t, r)
	testutil.FailErr(t, "close stage", st.Close())
	plans, err := h.reviews.List(t.Context())
	testutil.FailErr(t, "list ready", err)
	if len(plans) != 1 || plans[0].State != "ready" {
		t.Fatalf("ready plan = %+v", plans)
	}
	applyIn := relation.Intent{
		Origin: relation.Origin{SessionID: "s1", Agent: "agent", Turn: 1},
		RootID: h.entry.Key, OperationID: "reconcile-apply",
		Apply: &relation.Apply{PlanID: plans[0].Intent.PlanID, Digest: plans[0].Digest},
	}
	applyID, _, err := applyIn.Outbox()
	testutil.FailErr(t, "apply outbox", err)
	applyIn.PlanID = applyID
	claim, err := h.reviews.claimApply(t.Context(), applyIn)
	testutil.FailErr(t, "claimApply", err)
	if claim.kind != applyRunClaimed {
		t.Fatalf("claim kind = %v, want applyRunClaimed", claim.kind)
	}
	// Simulate crash after publication wrote JournalIDs on P, before terminal save.
	claim.target.JournalIDs = []string{"j-apply-reconcile"}
	_, err = h.reviews.save(t.Context(), claim.target, ReviewApplying)
	testutil.FailErr(t, "save applying with journal", err)
	h.observed["j-apply-reconcile"] = true
	h.reopen(t, true)
	testutil.FailErr(t, "RecoverPending applyReconcile", h.reviews.RecoverPending(t.Context()))
	if h.applies != 0 {
		t.Fatalf("applyReconcile must not replay publish: applies=%d", h.applies)
	}
	gotP, err := h.reviews.get(t.Context(), plans[0].Intent.PlanID)
	testutil.FailErr(t, "get P", err)
	gotA, err := h.reviews.get(t.Context(), applyIn.PlanID)
	testutil.FailErr(t, "get A", err)
	if gotP.State != "applied" || gotA.State != "applied" {
		t.Fatalf("reconciled states = P:%s A:%s, want applied/applied", gotP.State, gotA.State)
	}

	// 2. Failed receipt save: P reached terminal applied while winning A stayed applying.
	// RecoverPending syncs A to applied without replaying publish.
	gotA.State = "applying"
	_, err = h.reviews.save(t.Context(), gotA, ReviewApplied)
	testutil.FailErr(t, "revert A to applying", err)
	h.reopen(t, true)
	testutil.FailErr(t, "RecoverPending terminal sync", h.reviews.RecoverPending(t.Context()))
	gotA, err = h.reviews.get(t.Context(), applyIn.PlanID)
	testutil.FailErr(t, "get synced A", err)
	if gotA.State != "applied" || h.applies != 0 {
		t.Fatalf("terminal receipt sync = %+v applies=%d", gotA, h.applies)
	}

	// 3. Direct standalone edit plan left applying with zero JournalIDs resumes via RecoverPending,
	// and an apply_requests targeting a refused/failed plan is refused with plan_already_<state>.
	h2 := newStagedIntentHarness(t, nil)
	st2, r2 := h2.openStaged(t, "standalone-applying")
	mustRun(t, r2, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT s.snapshot_id,d.id,'ResumedDirect',1 FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'")
	closeReader(t, r2)
	testutil.FailErr(t, "close stage", st2.Close())
	plans2, err := h2.reviews.List(t.Context())
	testutil.FailErr(t, "list plans2", err)
	plans2[0].State = "applying"
	_, err = h2.reviews.save(t.Context(), plans2[0], ReviewReady)
	testutil.FailErr(t, "mark applying", err)
	h2.reopen(t, true)
	testutil.FailErr(t, "RecoverPending standalone applying", h2.reviews.RecoverPending(t.Context()))
	if h2.applies != 1 {
		t.Fatalf("standalone applying recovery applies = %d, want 1", h2.applies)
	}
	got2, err := h2.reviews.get(t.Context(), plans2[0].Intent.PlanID)
	testutil.FailErr(t, "get got2", err)
	if got2.State != "applied" {
		t.Fatalf("standalone applying final state = %s, want applied", got2.State)
	}
	// Empty Apply payload and invalid/terminal target refusals.
	badApply := relation.Intent{
		Origin: relation.Origin{SessionID: "s1", Agent: "agent", Turn: 1},
		RootID: h2.entry.Key, OperationID: "bad-apply",
		Apply: &relation.Apply{},
	}
	badID, _, err := badApply.Outbox()
	testutil.FailErr(t, "bad outbox", err)
	badApply.PlanID = badID
	if err := enqueueOne(t.Context(), h2.reviews, badApply); err == nil {
		t.Fatal("empty Apply must be refused")
	}
}

// TestStagedIntentsSingleSourceOfTruthEveryDeclaredIntentAndOrdinaryTable
// enforces F26: every declared intent table in schema.IntentTables() is excluded
// from staged database changesets while delivering its host request, whereas an
// ordinary user table enters the staged changeset both standalone and in mixed
// transactions alongside each declared intent table.
func TestStagedIntentsSingleSourceOfTruthEveryDeclaredIntentAndOrdinaryTable(t *testing.T) {
	declared := schema.IntentTables()
	if len(declared) == 0 {
		t.Fatal("schema.IntentTables() must not be empty")
	}
	covered := map[string]bool{}
	for _, intent := range declared {
		covered[intent.Name] = true
		t.Run("standalone/"+intent.Name, func(t *testing.T) {
			h := newStagedIntentHarness(t, nil)
			st, r := h.openStaged(t, "ssot-standalone-"+intent.Name)
			switch intent.Name {
			case "rename_requests":
				mustRun(t, r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT s.snapshot_id,d.id,'RenamedSSOT',1 FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'")
			case "retarget_requests":
				mustRun(t, r, "INSERT INTO retarget_requests(snapshot_id,site_id,expected_callee_id,replacement_id,preview) SELECT s.snapshot_id,c.site_id,c.callee_id,d.id,1 FROM calls c CROSS JOIN snapshot s CROSS JOIN definitions d WHERE d.name='Beta'")
			case "apply_requests":
				mustRun(t, r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT s.snapshot_id,d.id,'PreviewSSOT',1 FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'")
				plans, err := h.reviews.List(t.Context())
				testutil.FailErr(t, "list preview", err)
				mustRun(t, r, fmt.Sprintf("INSERT INTO apply_requests(plan_id,digest) VALUES('%s','%s')", plans[0].Intent.PlanID, plans[0].Digest))
			default:
				t.Fatalf("unhandled declared intent table %q in F26 guard", intent.Name)
			}
			closeReader(t, r)
			ch, err := st.Changes()
			testutil.FailErr(t, "staged changes", err)
			if len(ch.Changeset) != 0 || ch.Written {
				t.Fatalf("standalone %s polluted staged changeset: len=%d written=%t", intent.Name, len(ch.Changeset), ch.Written)
			}
			testutil.FailErr(t, "close stage", st.Close())
		})

		t.Run("mixed/"+intent.Name, func(t *testing.T) {
			h := newStagedIntentHarness(t, nil)
			st, r := h.openStaged(t, "ssot-mixed-"+intent.Name)
			mustRun(t, r, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v TEXT)")
			var previewPlan Review
			if intent.Name == "apply_requests" {
				mustRun(t, r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT s.snapshot_id,d.id,'MixedApply',1 FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'")
				plans, err := h.reviews.List(t.Context())
				testutil.FailErr(t, "list preview", err)
				previewPlan = plans[0]
			}
			mustRun(t, r, "BEGIN")
			mustRun(t, r, "INSERT INTO notes VALUES(1, 'ordinary')")
			switch intent.Name {
			case "rename_requests":
				mustRun(t, r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT s.snapshot_id,d.id,'MixedRename',1 FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'")
			case "retarget_requests":
				mustRun(t, r, "INSERT INTO retarget_requests(snapshot_id,site_id,expected_callee_id,replacement_id,preview) SELECT s.snapshot_id,c.site_id,c.callee_id,d.id,1 FROM calls c CROSS JOIN snapshot s CROSS JOIN definitions d WHERE d.name='Beta'")
			case "apply_requests":
				mustRun(t, r, fmt.Sprintf("INSERT INTO apply_requests(plan_id,digest) VALUES('%s','%s')", previewPlan.Intent.PlanID, previewPlan.Digest))
			}
			testutil.FailErr(t, "mixed commit", r.Commit())
			closeReader(t, r)
			ch, err := st.Changes()
			testutil.FailErr(t, "mixed staged changes", err)
			if len(ch.Changeset) == 0 || !ch.Written {
				t.Fatalf("mixed %s + ordinary table must record ordinary table in staged changeset: len=%d written=%t", intent.Name, len(ch.Changeset), ch.Written)
			}
			plans, err := h.reviews.List(t.Context())
			testutil.FailErr(t, "list mixed plans", err)
			if len(plans) == 0 {
				t.Fatalf("mixed %s did not deliver host intent", intent.Name)
			}
			testutil.FailErr(t, "close stage", st.Close())
		})
	}
	if len(covered) != len(declared) {
		t.Fatalf("covered %d of %d declared intent tables", len(covered), len(declared))
	}

	// Decision 218: quoted whitespace and non-ASCII lookalikes are ordinary user
	// tables under SQLite ASCII folding and must survive in staged changesets.
	for _, lookalike := range []string{" rename_requests ", "rename_reque\u017fts"} {
		t.Run("lookalike/"+lookalike, func(t *testing.T) {
			h := newStagedIntentHarness(t, nil)
			st, r := h.openStaged(t, "ssot-lookalike")
			mustRun(t, r, `CREATE TABLE "`+lookalike+`"(k INTEGER PRIMARY KEY, v TEXT)`)
			mustRun(t, r, `INSERT INTO "`+lookalike+`" VALUES(1, 'ordinary-data')`)
			closeReader(t, r)
			ch, err := st.Changes()
			testutil.FailErr(t, "lookalike staged changes", err)
			if len(ch.Changeset) == 0 || !ch.Written {
				t.Fatalf("lookalike %q was wrongly excluded from staged changeset: len=%d written=%t", lookalike, len(ch.Changeset), ch.Written)
			}
			testutil.FailErr(t, "close stage", st.Close())
		})
	}
}

// TestStagedIntentsDurableApplyOutcomesOverlapAndFailedSave verifies Decision 219:
// (1) same-request overlap while the winner is in progress returns transient ErrBusy
// without overwriting the winner as failed; (2) a failed terminal apply receipt save
// propagates the storage error and keeps howl_outbox intact for both successful and
// refused outcomes, and reopen finishes cleanly with zero duplicate effect.
func TestStagedIntentsDurableApplyOutcomesOverlapAndFailedSave(t *testing.T) {
	// 1. Same-request overlap while winner A1 is in progress.
	started := make(chan struct{})
	release := make(chan struct{})
	h := newStagedIntentHarness(t, func(base Publish) Publish {
		return func(ctx context.Context, in relation.Intent, p relation.Preview, bases []string, record func([]string) error) ([]FileResult, error) {
			close(started)
			<-release
			return base(ctx, in, p, bases, record)
		}
	})
	st, r := h.openStaged(t, "overlap-preview")
	mustRun(t, r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT s.snapshot_id,d.id,'OverlapOK',1 FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'")
	closeReader(t, r)
	testutil.FailErr(t, "close stage", st.Close())
	plans, err := h.reviews.List(t.Context())
	testutil.FailErr(t, "list plans", err)
	applyIn := relation.Intent{
		Origin: relation.Origin{SessionID: "s1", Agent: "agent", Turn: 1},
		RootID: h.entry.Key, OperationID: "overlap-apply",
		Apply: &relation.Apply{PlanID: plans[0].Intent.PlanID, Digest: plans[0].Digest},
	}
	applyID, _, err := applyIn.Outbox()
	testutil.FailErr(t, "apply outbox", err)
	applyIn.PlanID = applyID

	winnerDone := make(chan error, 1)
	go func() { winnerDone <- enqueueOne(t.Context(), h.reviews, applyIn) }()
	<-started

	// Concurrent replay of the SAME winning request A1 must get transient ErrBusy
	// and MUST NOT overwrite A1 with failed.
	overlapErr := enqueueOne(t.Context(), h.reviews, applyIn)
	if !errors.Is(overlapErr, ErrBusy) || shell.IsDurableOutcome(overlapErr) {
		t.Fatalf("same-request overlap err = %v, want non-durable ErrBusy", overlapErr)
	}
	midA, err := h.reviews.get(t.Context(), applyIn.PlanID)
	testutil.FailErr(t, "get mid A1", err)
	if midA.State != "applying" {
		t.Fatalf("overlap overwrote in-progress winner A1: state=%s", midA.State)
	}
	close(release)
	testutil.FailErr(t, "winner A1", <-winnerDone)
	gotP, err := h.reviews.get(t.Context(), plans[0].Intent.PlanID)
	testutil.FailErr(t, "get P", err)
	gotA, err := h.reviews.get(t.Context(), applyIn.PlanID)
	testutil.FailErr(t, "get A1", err)
	if gotP.State != "applied" || gotA.State != "applied" || h.applies != 1 {
		t.Fatalf("post-overlap state = P:%s A:%s applies=%d", gotP.State, gotA.State, h.applies)
	}
	h.reopen(t, true)
	testutil.FailErr(t, "reopen replay A1", enqueueOne(t.Context(), h.reviews, applyIn))
	if h.applies != 1 {
		t.Fatalf("reopen replay duplicated effect: applies=%d", h.applies)
	}

	// 2. Failed terminal receipt save on A for BOTH successful and refused outcomes:
	// howl_outbox must stay intact until a reopen persists the terminal receipt.
	for _, tc := range []struct {
		name      string
		moveFile  bool
		wantState string
		wantApply int
	}{
		{name: "applied", moveFile: false, wantState: "applied", wantApply: 1},
		{name: "refused", moveFile: true, wantState: "failed", wantApply: 0},
	} {
		t.Run("failed_receipt_save/"+tc.name, func(t *testing.T) {
			h2 := newStagedIntentHarness(t, nil)
			st2, r2 := h2.openStaged(t, "save-fail-preview-"+tc.name)
			mustRun(t, r2, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) SELECT s.snapshot_id,d.id,'SaveFail',1 FROM definitions d CROSS JOIN snapshot s WHERE d.name='Alpha'")
			closeReader(t, r2)
			testutil.FailErr(t, "close stage", st2.Close())
			ps, err := h2.reviews.List(t.Context())
			testutil.FailErr(t, "list ready", err)
			if tc.moveFile {
				h2.src.setFile(t, "main.go", "package p\nfunc Alpha() { moved := 1; _ = moved }\n")
				h2.src.snapID = "snap-v2"
			}
			// Inject a real SQLite trigger that aborts ONLY the terminal save of the apply_requests receipt.
			testutil.FailErr(t, "install abort trigger", h2.reviews.access(t.Context(), true, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(),
					fmt.Sprintf("CREATE TRIGGER fail_apply_terminal BEFORE UPDATE ON reviews WHEN NEW.plan != '%s' AND NEW.state IN ('applied','failed','refused','partial') BEGIN SELECT RAISE(ABORT, 'simulated_terminal_save_failure'); END",
						strings.ReplaceAll(ps[0].Intent.PlanID, "'", "''")))
				return err
			}))
			st3, r3 := h2.openStaged(t, "save-fail-apply-"+tc.name)
			_, execErr := run(r3, fmt.Sprintf("INSERT INTO apply_requests(plan_id,digest) VALUES('%s','%s')", ps[0].Intent.PlanID, ps[0].Digest))
			if execErr == nil || shell.IsDurableOutcome(execErr) {
				t.Fatalf("failed terminal receipt save must return non-durable error, got %v", execErr)
			}
			// Independent outbox oracle: howl_outbox row MUST still be present!
			outboxCount := countOutboxRows(t, st3.Path())
			if outboxCount != 1 {
				t.Fatalf("howl_outbox prematurely deleted on failed terminal receipt save: count=%d", outboxCount)
			}
			closeReader(t, r3)
			// Remove the injected trigger and open a second staged connection on st3:
			// delivery must finish the pending outbox row, persist the terminal receipt,
			// delete howl_outbox, and produce ZERO duplicate publish calls.
			testutil.FailErr(t, "drop abort trigger", h2.reviews.access(t.Context(), true, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), "DROP TRIGGER fail_apply_terminal")
				return err
			}))
			r4, err := shell.OpenStaged(t.Context(), shell.Invocation{
				Args: []string{h2.operand}, Broker: singleStageBroker{Broker: h2.broker, stage: st3}, Budget: &stageBudget{},
				Origin: relation.Origin{SessionID: "s1", Agent: "agent", Turn: 1}, OperationID: "save-fail-reopen-" + tc.name, Previews: h2.reviews,
			})
			testutil.FailErr(t, "reopen staged after terminal save failure", err)
			closeReader(t, r4)
			if got := countOutboxRows(t, st3.Path()); got != 0 {
				t.Fatalf("howl_outbox not drained after recovery reopen: count=%d", got)
			}
			testutil.FailErr(t, "close stage", st3.Close())
			// Full durable restart from storage alone (no live stage): both target
			// and winning apply receipt must be terminal with zero duplicate effect.
			h2.reopen(t, true)
			testutil.FailErr(t, "RecoverPending after restart", h2.reviews.RecoverPending(t.Context()))
			if h2.applies != tc.wantApply {
				t.Fatalf("recovery applies = %d, want %d (no duplicate effect)", h2.applies, tc.wantApply)
			}
			gotTarget, err := h2.reviews.get(t.Context(), ps[0].Intent.PlanID)
			testutil.FailErr(t, "get target", err)
			if string(gotTarget.State) != tc.wantState || gotTarget.ClaimedBy == "" {
				t.Fatalf("target final state = %+v, want state=%s with ClaimedBy", gotTarget, tc.wantState)
			}
			gotApply, err := h2.reviews.get(t.Context(), gotTarget.ClaimedBy)
			testutil.FailErr(t, "get apply receipt", err)
			if string(gotApply.State) != tc.wantState {
				t.Fatalf("apply receipt final state = %s, want %s", gotApply.State, tc.wantState)
			}
		})
	}
}

func countOutboxRows(t *testing.T, dbPath string) int {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open staged db for outbox count", err)
	defer func() { _ = db.Close() }()
	var n int
	testutil.FailErr(t, "count howl_outbox", db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM howl_outbox").Scan(&n))
	return n
}

func TestStagedIntentsOneGoodOneStaleIDAndMissingDigest(t *testing.T) {
	h := newStagedIntentHarness(t, nil)
	st, r := h.openStaged(t, "one-good-one-stale")

	// 1. One good ID + one stale ID names only the stale ID, not "no_target_matched".
	_, err := run(r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) VALUES('snap-v1','def-alpha','Alpha2'),('snap-v1','def-stale','Stale2')")
	var out *shell.IntentOutcomeError
	if !errors.As(err, &out) || shell.Kind(err) != shell.EditRequestRefused || out.Reason != "unmatched_targets" || !slices.Equal(out.UnmatchedTargets, []string{"def-stale"}) {
		t.Fatalf("one good + one stale err = %v (out=%+v), want unmatched_targets [def-stale]", err, out)
	}

	// 2. Zero matching IDs yields no_target_matched and names the unmatched IDs.
	_, err = run(r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) VALUES('snap-v1','def-stale','Stale2')")
	out = nil
	if !errors.As(err, &out) || shell.Kind(err) != shell.EditRequestRefused || out.Reason != "no_target_matched" || !slices.Equal(out.UnmatchedTargets, []string{"def-stale"}) {
		t.Fatalf("all stale err = %v (out=%+v), want no_target_matched [def-stale]", err, out)
	}

	// 2b. Preview with one good + one stale ID names the stale ID just like a direct edit.
	_, err = run(r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) VALUES('snap-v1','def-alpha','Alpha2',1),('snap-v1','def-stale','Stale2',1)")
	out = nil
	if !errors.As(err, &out) || shell.Kind(err) != shell.EditRequestRefused || out.Reason != "unmatched_targets" || !slices.Equal(out.UnmatchedTargets, []string{"def-stale"}) {
		t.Fatalf("preview one good + one stale err = %v (out=%+v), want unmatched_targets [def-stale]", err, out)
	}

	// 2c. Preview with an unreadable source returns the read error rather than masking it.
	h.src.loadErr = shell.Classify(shell.Unreadable, errors.New("temporary source read failure"))
	_, err = run(r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) VALUES('snap-v1','def-alpha','Alpha2',1)")
	if err == nil || shell.Kind(err) != shell.Unreadable {
		t.Fatalf("preview unreadable source err = %v (kind=%s), want Unreadable", err, shell.Kind(err))
	}
	h.src.loadErr = nil

	// 3. Matched ID whose file has no digest is incomplete_inventory, not a missing ID.
	testutil.FailErr(t, "remove beta.go", os.Remove(filepath.Join(h.src.rootDir, "beta.go")))
	_, err = run(r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) VALUES('snap-v1','def-beta','Beta2')")
	out = nil
	if !errors.As(err, &out) || shell.Kind(err) != shell.EditRequestRefused || out.Reason != "incomplete_inventory" || len(out.UnmatchedTargets) != 0 {
		t.Fatalf("missing digest err = %v (out=%+v), want incomplete_inventory", err, out)
	}

	closeReader(t, r)
	testutil.FailErr(t, "close stage", st.Close())
}

func TestStagedIntentsPartialTwoFileWrite(t *testing.T) {
	failSecond := true
	var h *stagedIntentHarness
	h = newStagedIntentHarness(t, func(base Publish) Publish {
		return func(ctx context.Context, in relation.Intent, p relation.Preview, bases []string, prepared func([]string) error) ([]FileResult, error) {
			if !failSecond {
				return base(ctx, in, p, bases, prepared)
			}
			failSecond = false
			if err := prepared(bases); err != nil {
				return nil, err
			}
			// Simulate file 1 saved and file 2 changing between check and write.
			byFile := map[string][]relation.Hunk{}
			for _, hk := range p.Hunks {
				byFile[hk.Path] = append(byFile[hk.Path], hk)
			}
			paths := slices.Sorted(maps.Keys(byFile))
			if len(paths) != 2 {
				return nil, fmt.Errorf("expected 2 files, got %v", paths)
			}
			first := paths[0]
			raw, err := os.ReadFile(filepath.Join(h.src.rootDir, first))
			if err != nil {
				return nil, err
			}
			hunks := byFile[first]
			slices.SortFunc(hunks, func(a, b relation.Hunk) int { return b.Start - a.Start })
			for _, hk := range hunks {
				raw = append(raw[:hk.Start], append([]byte(hk.Replacement), raw[hk.End:]...)...)
			}
			if err := os.WriteFile(filepath.Join(h.src.rootDir, first), raw, 0o600); err != nil {
				return nil, err
			}
			return []FileResult{FileSaved, FileNotSaved}, ErrSourceChanged
		}
	})
	origBeta, err := os.ReadFile(filepath.Join(h.src.rootDir, "beta.go"))
	testutil.FailErr(t, "read orig beta.go", err)
	origMain, err := os.ReadFile(filepath.Join(h.src.rootDir, "main.go"))
	testutil.FailErr(t, "read orig main.go", err)

	st, r := h.openStaged(t, "partial-two-file")
	mustRun(t, r, "BEGIN")
	mustRun(t, r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) VALUES('snap-v1','def-alpha','Alpha2'),('snap-v1','def-beta','Beta2')")
	err = r.Commit()
	var out *shell.IntentOutcomeError
	if !errors.As(err, &out) || shell.Kind(err) != shell.EditRequestRefused || out.State != "partial" || out.Cause() != shell.EditPartial {
		t.Fatalf("partial write err = %v (kind=%s, out=%+v), want partial EditRequestRefused", err, shell.Kind(err), out)
	}
	if !slices.Equal(out.SavedFiles, []string{"beta.go"}) || !slices.Equal(out.UnsavedFiles, []string{"main.go"}) {
		t.Fatalf("saved=%v unsaved=%v, want [beta.go] / [main.go]", out.SavedFiles, out.UnsavedFiles)
	}
	closeReader(t, r)
	testutil.FailErr(t, "close stage", st.Close())

	// File 1 changed; file 2 did not.
	afterBeta, err := os.ReadFile(filepath.Join(h.src.rootDir, "beta.go"))
	testutil.FailErr(t, "read beta.go", err)
	afterMain, err := os.ReadFile(filepath.Join(h.src.rootDir, "main.go"))
	testutil.FailErr(t, "read main.go", err)
	if !strings.Contains(string(afterBeta), "Beta2") || string(afterMain) != string(origMain) {
		t.Fatalf("unexpected disk state: beta=%q main=%q", afterBeta, afterMain)
	}

	// Undo file 1, then issue a new request for the remaining file (main.go).
	testutil.FailErr(t, "undo beta.go", os.WriteFile(filepath.Join(h.src.rootDir, "beta.go"), origBeta, 0o600))
	st2, r2 := h.openStaged(t, "follow-up-main")
	mustRun(t, r2, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) VALUES('snap-v1','def-alpha','Alpha2')")
	closeReader(t, r2)
	testutil.FailErr(t, "close stage 2", st2.Close())
	finalMain, err := os.ReadFile(filepath.Join(h.src.rootDir, "main.go"))
	testutil.FailErr(t, "read final main.go", err)
	if !strings.Contains(string(finalMain), "Alpha2") {
		t.Fatalf("follow-up rename did not apply to main.go: %q", finalMain)
	}
}

func TestStagedIntentsPartialTwoFileWriteViaApplyRequests(t *testing.T) {
	var h *stagedIntentHarness
	h = newStagedIntentHarness(t, func(Publish) Publish {
		return func(_ context.Context, _ relation.Intent, p relation.Preview, bases []string, prepared func([]string) error) ([]FileResult, error) {
			if err := prepared(bases); err != nil {
				return nil, err
			}
			byFile := map[string][]relation.Hunk{}
			for _, hk := range p.Hunks {
				byFile[hk.Path] = append(byFile[hk.Path], hk)
			}
			paths := slices.Sorted(maps.Keys(byFile))
			first := paths[0]
			raw, err := os.ReadFile(filepath.Join(h.src.rootDir, first))
			if err != nil {
				return nil, err
			}
			hunks := byFile[first]
			slices.SortFunc(hunks, func(a, b relation.Hunk) int { return b.Start - a.Start })
			for _, hk := range hunks {
				raw = append(raw[:hk.Start], append([]byte(hk.Replacement), raw[hk.End:]...)...)
			}
			if err := os.WriteFile(filepath.Join(h.src.rootDir, first), raw, 0o600); err != nil {
				return nil, err
			}
			return []FileResult{FileSaved, FileNotSaved}, ErrSourceChanged
		}
	})

	// 1. Preview a 2-file rename plan.
	st, r := h.openStaged(t, "preview-two-file")
	mustRun(t, r, "INSERT INTO rename_requests(snapshot_id,definition_id,new_name,preview) VALUES('snap-v1','def-alpha','Alpha2',1),('snap-v1','def-beta','Beta2',1)")
	closeReader(t, r)
	testutil.FailErr(t, "close preview stage", st.Close())
	plans, err := h.reviews.List(t.Context())
	testutil.FailErr(t, "list preview", err)
	if len(plans) != 1 || plans[0].State != ReviewReady {
		t.Fatalf("expected 1 ready plan, got %+v", plans)
	}

	// 2. Apply via apply_requests in a later call: partial write reports SavedFiles/UnsavedFiles.
	applyIn := relation.Intent{
		Origin:      relation.Origin{SessionID: "s1", Agent: "agent", Turn: 2},
		RootID:      h.entry.Key,
		OperationID: "apply-partial",
		Apply:       &relation.Apply{PlanID: plans[0].Intent.PlanID, Digest: plans[0].Digest},
	}
	applyID, _, err := applyIn.Outbox()
	testutil.FailErr(t, "apply outbox", err)
	applyIn.PlanID = applyID

	firstErr := enqueueOne(t.Context(), h.reviews, applyIn)
	var out *shell.IntentOutcomeError
	if !errors.As(firstErr, &out) || shell.Kind(firstErr) != shell.EditRequestRefused || out.State != "partial" {
		t.Fatalf("first apply err = %v (kind=%s, out=%+v), want partial EditRequestRefused", firstErr, shell.Kind(firstErr), out)
	}
	if !slices.Equal(out.SavedFiles, []string{"beta.go"}) || !slices.Equal(out.UnsavedFiles, []string{"main.go"}) {
		t.Fatalf("first apply saved=%v unsaved=%v, want [beta.go]/[main.go]", out.SavedFiles, out.UnsavedFiles)
	}

	// 3. Replaying the same apply_requests after a full restart preserves SavedFiles/UnsavedFiles.
	h.reopen(t, true)
	replayErr := enqueueOne(t.Context(), h.reviews, applyIn)
	out = nil
	if !errors.As(replayErr, &out) || shell.Kind(replayErr) != shell.EditRequestRefused || out.State != "partial" {
		t.Fatalf("replayed apply err = %v (kind=%s, out=%+v), want partial EditRequestRefused", replayErr, shell.Kind(replayErr), out)
	}
	if !slices.Equal(out.SavedFiles, []string{"beta.go"}) || !slices.Equal(out.UnsavedFiles, []string{"main.go"}) {
		t.Fatalf("replayed apply saved=%v unsaved=%v, want [beta.go]/[main.go]", out.SavedFiles, out.UnsavedFiles)
	}
}

func TestOverlappingPlansNewerAlwaysWinsAndApplyingReturnToReady(t *testing.T) {
	ctx := t.Context()
	makeIntent := func(t *testing.T, key, op string, renames []relation.Rename) relation.Intent {
		t.Helper()
		in := relation.Intent{
			Origin:      relation.Origin{SessionID: "s1", Agent: "agent", Turn: 1},
			RootID:      key,
			OperationID: op,
			SnapshotID:  "snap-v1",
			PreviewOnly: true,
			Rename:      renames,
		}
		id, _, err := in.Outbox()
		testutil.FailErr(t, "outbox "+op, err)
		in.PlanID = id
		return in
	}

	// 1. Older plan for [B, A] waits on failed read, newer plan for [A] becomes ready,
	// then older plan finishes read -> older is canceled, newer stays ready.
	t.Run("older_pending_loses_to_newer_ready", func(t *testing.T) {
		h := newStagedIntentHarness(t, nil)
		failFirst := true
		origPropose := h.reviews.propose
		h.reviews.propose = func(ctx context.Context, in relation.Intent) (relation.Preview, []string, error) {
			if failFirst && len(in.Rename) == 2 {
				failFirst = false
				return relation.Preview{}, nil, ErrBusy
			}
			return origPropose(ctx, in)
		}
		older := makeIntent(t, h.entry.Key, "older-ba", []relation.Rename{{DefinitionID: "def-beta", NewName: "B2"}, {DefinitionID: "def-alpha", NewName: "A2"}})
		newer := makeIntent(t, h.entry.Key, "newer-a", []relation.Rename{{DefinitionID: "def-alpha", NewName: "A3"}})
		if err := enqueueOne(ctx, h.reviews, older); !errors.Is(err, ErrBusy) {
			t.Fatalf("expected older plan to stay pending on ErrBusy, got %v", err)
		}
		testutil.FailErr(t, "enqueue newer", enqueueOne(ctx, h.reviews, newer))
		testutil.FailErr(t, "retry older", enqueueOne(ctx, h.reviews, older))
		gotOlder, err := h.reviews.get(ctx, older.PlanID)
		testutil.FailErr(t, "get older", err)
		gotNewer, err := h.reviews.get(ctx, newer.PlanID)
		testutil.FailErr(t, "get newer", err)
		if gotOlder.State != ReviewCanceled || gotNewer.State != ReviewReady {
			t.Fatalf("older=%s newer=%s, want canceled / ready", gotOlder.State, gotNewer.State)
		}
	})

	// 2. Older plan for [A, B] is ready, newer plan for [B] becomes ready -> older is canceled.
	t.Run("newer_ready_cancels_older_overlapping", func(t *testing.T) {
		h := newStagedIntentHarness(t, nil)
		older := makeIntent(t, h.entry.Key, "older-ab", []relation.Rename{{DefinitionID: "def-alpha", NewName: "A2"}, {DefinitionID: "def-beta", NewName: "B2"}})
		newer := makeIntent(t, h.entry.Key, "newer-b", []relation.Rename{{DefinitionID: "def-beta", NewName: "B3"}})
		testutil.FailErr(t, "enqueue older", enqueueOne(ctx, h.reviews, older))
		testutil.FailErr(t, "enqueue newer", enqueueOne(ctx, h.reviews, newer))
		gotOlder, err := h.reviews.get(ctx, older.PlanID)
		testutil.FailErr(t, "get older", err)
		gotNewer, err := h.reviews.get(ctx, newer.PlanID)
		testutil.FailErr(t, "get newer", err)
		if gotOlder.State != ReviewCanceled || gotNewer.State != ReviewReady {
			t.Fatalf("older=%s newer=%s, want canceled / ready", gotOlder.State, gotNewer.State)
		}
	})

	// 3. Returning from applying -> ready cancels older overlapping ready plan, and is
	// canceled when a newer overlapping ready plan exists.
	t.Run("applying_return_to_ready_respects_order", func(t *testing.T) {
		h := newStagedIntentHarness(t, nil)
		p1 := makeIntent(t, h.entry.Key, "p1-ab", []relation.Rename{{DefinitionID: "def-alpha", NewName: "A2"}, {DefinitionID: "def-beta", NewName: "B2"}})
		p2 := makeIntent(t, h.entry.Key, "p2-b", []relation.Rename{{DefinitionID: "def-beta", NewName: "B3"}})
		testutil.FailErr(t, "enqueue p1", enqueueOne(ctx, h.reviews, p1))
		item1, err := h.reviews.get(ctx, p1.PlanID)
		testutil.FailErr(t, "get p1", err)
		item1.State = ReviewApplying
		item1, err = h.reviews.save(ctx, item1, ReviewReady)
		testutil.FailErr(t, "p1 applying", err)
		testutil.FailErr(t, "enqueue p2", enqueueOne(ctx, h.reviews, p2))
		// p1 returns from applying -> ready while newer p2 is ready: p1 must become canceled.
		item1.State = ReviewReady
		item1, err = h.reviews.save(ctx, item1, ReviewApplying)
		testutil.FailErr(t, "p1 return to ready", err)
		gotP2, err := h.reviews.get(ctx, p2.PlanID)
		testutil.FailErr(t, "get p2", err)
		if item1.State != ReviewCanceled || gotP2.State != ReviewReady {
			t.Fatalf("p1=%s p2=%s, want canceled / ready", item1.State, gotP2.State)
		}
	})
}

func TestClaimApplyTargetPlanReadFailureReturnsErrorThenNamesFiles(t *testing.T) {
	ctx := t.Context()
	h := newStagedIntentHarness(t, nil)

	// Seed a target plan P that reached ReviewPartial with one saved file and one unsaved file,
	// and a terminal apply_requests receipt A pointing to P without Results/Preview on the receipt.
	targetIn := relation.Intent{
		Origin:      relation.Origin{SessionID: "s1", Agent: "agent", Turn: 1},
		RootID:      h.entry.Key,
		SnapshotID:  "snap-1",
		OperationID: "op-target",
		PreviewOnly: true,
		Rename:      []relation.Rename{{DefinitionID: "def-alpha", NewName: "Alpha2"}},
	}
	targetID, _, err := targetIn.Outbox()
	testutil.FailErr(t, "target outbox", err)
	targetIn.PlanID = targetID

	applyIn := relation.Intent{
		Origin:      relation.Origin{SessionID: "s1", Agent: "agent", Turn: 2},
		RootID:      h.entry.Key,
		OperationID: "op-apply",
		Apply:       &relation.Apply{PlanID: targetID, Digest: "digest-1"},
	}
	applyID, _, err := applyIn.Outbox()
	testutil.FailErr(t, "apply outbox", err)
	applyIn.PlanID = applyID

	targetReview := Review{
		Intent:    targetIn,
		State:     ReviewPartial,
		ClaimedBy: applyID,
		Preview: relation.Preview{
			Hunks: []relation.Hunk{
				{Path: "saved.go", Start: 0, End: 1, Original: "a", Replacement: "b"},
				{Path: "unsaved.go", Start: 0, End: 1, Original: "c", Replacement: "d"},
			},
		},
		Bases:   []string{"base-saved", "base-unsaved"},
		Results: []FileResult{FileSaved, FileNotSaved},
	}
	wire, err := targetReview.proposalWire()
	testutil.FailErr(t, "target proposal wire", err)
	targetReview.Digest = h.reviews.digest(wire)
	applyIn.Apply.Digest = targetReview.Digest

	receiptReview := Review{
		Intent: applyIn,
		State:  ReviewPartial,
	}
	var savedPayload []byte
	testutil.FailErr(t, "seed partial target and terminal receipt", h.reviews.access(ctx, true, func(tx *sql.Tx) error {
		if err := h.reviews.upsertReceiptInTx(ctx, tx, targetReview); err != nil {
			return err
		}
		if err := h.reviews.upsertReceiptInTx(ctx, tx, receiptReview); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, "SELECT payload FROM reviews WHERE plan=? AND owner=?", targetID, h.entry.Key).Scan(&savedPayload)
	}))

	// Corrupt target plan payload so reading P inside claimApply fails once.
	testutil.FailErr(t, "corrupt target payload", h.reviews.access(ctx, true, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE reviews SET payload=? WHERE plan=? AND owner=?", []byte("{not-json"), targetID, h.entry.Key)
		return err
	}))

	err = h.reviews.enqueueApply(ctx, applyIn)
	if err == nil {
		t.Fatal("expected enqueueApply to return target plan read error")
	}
	var outcomeErr *shell.IntentOutcomeError
	if errors.As(err, &outcomeErr) {
		t.Fatalf("expected raw read error instead of uncertain IntentOutcomeError: %+v", outcomeErr)
	}

	// Restore target payload; next call returns the outcome naming both saved and unsaved files.
	testutil.FailErr(t, "restore target payload", h.reviews.access(ctx, true, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE reviews SET payload=? WHERE plan=? AND owner=?", savedPayload, targetID, h.entry.Key)
		return err
	}))

	err = h.reviews.enqueueApply(ctx, applyIn)
	if !errors.As(err, &outcomeErr) {
		t.Fatalf("expected IntentOutcomeError after restore, got %v", err)
	}
	if !slices.Equal(outcomeErr.SavedFiles, []string{"saved.go"}) || !slices.Equal(outcomeErr.UnsavedFiles, []string{"unsaved.go"}) {
		t.Fatalf("saved=%v unsaved=%v, want [saved.go] / [unsaved.go]", outcomeErr.SavedFiles, outcomeErr.UnsavedFiles)
	}
}

func TestApplyReceiptOverlapPreFirstFileFailurePreservesListAndReportsCanceled(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name   string
		pubErr error
	}{
		{name: "busy", pubErr: ErrBusy},
		{name: "plain_error", pubErr: errors.New("disk full")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h *stagedIntentHarness
			var p2 relation.Intent
			h = newStagedIntentHarness(t, func(Publish) Publish {
				return func(ctx context.Context, _ relation.Intent, _ relation.Preview, _ []string, _ func([]string) error) ([]FileResult, error) {
					// A newer overlapping plan becomes ready before publication fails prior to saving any file.
					testutil.FailErr(t, "enqueue newer overlapping p2", enqueueOne(ctx, h.reviews, p2))
					return nil, tc.pubErr
				}
			})
			p1 := makeIntent(t, h.entry.Key, "p1-overlap-"+tc.name, []relation.Rename{{DefinitionID: "def-alpha", NewName: "Alpha2"}})
			p2 = makeIntent(t, h.entry.Key, "p2-overlap-"+tc.name, []relation.Rename{{DefinitionID: "def-alpha", NewName: "Alpha3"}})
			testutil.FailErr(t, "enqueue p1", enqueueOne(ctx, h.reviews, p1))
			gotP1, err := h.reviews.get(ctx, p1.PlanID)
			testutil.FailErr(t, "get p1", err)

			applyIn := relation.Intent{
				Origin:      relation.Origin{SessionID: "s1", Agent: "agent", Turn: 2},
				RootID:      h.entry.Key,
				OperationID: "op-apply-" + tc.name,
				Apply:       &relation.Apply{PlanID: p1.PlanID, Digest: gotP1.Digest},
			}
			applyID, _, err := applyIn.Outbox()
			testutil.FailErr(t, "apply outbox", err)
			applyIn.PlanID = applyID

			err = h.reviews.enqueueApply(ctx, applyIn)
			var out *shell.IntentOutcomeError
			if !errors.As(err, &out) {
				t.Fatalf("enqueueApply err = %v, want *shell.IntentOutcomeError", err)
			}
			if out.State != string(ReviewCanceled) || out.Reason != "" || len(out.SavedFiles) != 0 || out.Cause() != shell.EditPlanClosed || !out.Durable {
				t.Fatalf("outcome = %+v (cause=%s), want canceled / empty reason / no saved files / EditPlanClosed / durable", out, out.Cause())
			}

			// Close and reopen the ledger; List and Catalog must remain readable and exclude receipts.
			h.reopen(t, true)
			listed, err := h.reviews.List(ctx)
			testutil.FailErr(t, "list after reopen", err)
			if len(listed) != 2 {
				t.Fatalf("listed count = %d, want 2 (p1 canceled, p2 ready)", len(listed))
			}
			byID := map[string]Review{}
			for _, item := range listed {
				if item.Intent.Apply != nil {
					t.Fatalf("List returned apply receipt %s", item.Intent.PlanID)
				}
				byID[item.Intent.PlanID] = item
			}
			if byID[p1.PlanID].State != ReviewCanceled || byID[p1.PlanID].Reason != "" {
				t.Fatalf("p1 after reopen = (%s, %q), want (canceled, \"\")", byID[p1.PlanID].State, byID[p1.PlanID].Reason)
			}
			if byID[p2.PlanID].State != ReviewReady || byID[p2.PlanID].Reason != "" {
				t.Fatalf("p2 after reopen = (%s, %q), want (ready, \"\")", byID[p2.PlanID].State, byID[p2.PlanID].Reason)
			}
			if _, err := h.reviews.Catalog(ctx, h.entry.Key); err != nil {
				t.Fatalf("Catalog after reopen failed: %v", err)
			}

			// Resend the same apply receipt once more after reopen.
			replayErr := h.reviews.enqueueApply(ctx, applyIn)
			var replayOut *shell.IntentOutcomeError
			if !errors.As(replayErr, &replayOut) {
				t.Fatalf("replay enqueueApply err = %v, want *shell.IntentOutcomeError", replayErr)
			}
			if replayOut.State != string(ReviewCanceled) || replayOut.Reason != "" || len(replayOut.SavedFiles) != 0 || replayOut.Cause() != shell.EditPlanClosed || !replayOut.Durable {
				t.Fatalf("replay outcome = %+v (cause=%s), want canceled / empty reason / no saved files / EditPlanClosed / durable", replayOut, replayOut.Cause())
			}

			// A damaged plan row must still fail List.
			testutil.FailErr(t, "corrupt plan p2", h.reviews.access(ctx, true, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, "UPDATE reviews SET payload=? WHERE plan=? AND owner=?", []byte("{corrupt"), p2.PlanID, h.entry.Key)
				return err
			}))
			if _, err := h.reviews.List(ctx); err == nil {
				t.Fatal("expected List to fail on damaged plan row")
			}
		})
	}
}

func TestSyncApplyReceiptAndWriteValidationAllStatesTable(t *testing.T) {
	ctx := t.Context()
	h := newStagedIntentHarness(t, nil)

	// Invalid (state, reason) pairs must be refused by save, update, and upsertReceiptInTx before writing.
	badPlan := makeIntent(t, h.entry.Key, "bad-pair", []relation.Rename{{DefinitionID: "def-alpha", NewName: "AlphaBad"}})
	testutil.FailErr(t, "enqueue bad-pair", enqueueOne(ctx, h.reviews, badPlan))
	gotBad, err := h.reviews.get(ctx, badPlan.PlanID)
	testutil.FailErr(t, "get bad-pair", err)
	gotBad.State = ReviewCanceled
	gotBad.Reason = "apply_failed"
	if _, err := h.reviews.save(ctx, gotBad, ReviewReady); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("save(canceled, apply_failed) = %v, want ErrUnavailable", err)
	}
	if err := h.reviews.access(ctx, true, func(tx *sql.Tx) error {
		return h.reviews.update(ctx, tx, gotBad, ReviewReady)
	}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("update(canceled, apply_failed) = %v, want ErrUnavailable", err)
	}
	badApply := relation.Intent{
		Origin:      relation.Origin{SessionID: "s1", Agent: "agent", Turn: 1},
		RootID:      h.entry.Key,
		OperationID: "op-bad-receipt",
		Apply:       &relation.Apply{PlanID: badPlan.PlanID, Digest: gotBad.Digest},
	}
	badApplyID, _, err := badApply.Outbox()
	testutil.FailErr(t, "badApply outbox", err)
	badApply.PlanID = badApplyID
	if err := h.reviews.access(ctx, true, func(tx *sql.Tx) error {
		return h.reviews.upsertReceiptInTx(ctx, tx, Review{Intent: badApply, State: ReviewCanceled, Reason: "apply_failed"})
	}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("upsertReceiptInTx(canceled, apply_failed) = %v, want ErrUnavailable", err)
	}

	// Table over all states x (nil error vs actual error): anything written by syncApplyReceipt must decode cleanly.
	errs := []struct {
		name string
		err  error
	}{
		{name: "nil", err: nil},
		{name: "busy", err: ErrBusy},
		{name: "plain", err: errors.New("boom")},
	}
	validReason := map[ReviewState]relation.ReviewReason{
		ReviewRefused:     relation.ReasonSourceChanged,
		ReviewFailed:      relation.ReasonSourceChanged,
		ReviewUnconfirmed: relation.ReasonInspectSourceLedger,
	}
	for i, state := range AllReviewStateValues() {
		for j, ec := range errs {
			for k, baseReason := range []relation.ReviewReason{"", validReason[state]} {
				if k == 1 && baseReason == "" {
					continue
				}
				name := fmt.Sprintf("%s/%s/reason=%q", state, ec.name, baseReason)
				t.Run(name, func(t *testing.T) {
					applyIn := relation.Intent{
						Origin:      relation.Origin{SessionID: "s1", Agent: "agent", Turn: i*10 + j*2 + k + 10},
						RootID:      h.entry.Key,
						OperationID: fmt.Sprintf("op-tbl-%d-%d-%d", i, j, k),
						Apply:       &relation.Apply{PlanID: fmt.Sprintf("target-%d-%d-%d", i, j, k), Digest: "d"},
					}
					id, _, err := applyIn.Outbox()
					testutil.FailErr(t, "outbox", err)
					applyIn.PlanID = id

					targetOutcome := Review{State: state, Reason: baseReason}
					syncErr := h.reviews.syncApplyReceipt(ctx, applyIn, targetOutcome, ec.err)

					var stored Review
					var found bool
					testutil.FailErr(t, "read stored receipt", h.reviews.access(ctx, false, func(tx *sql.Tx) error {
						var readErr error
						stored, found, readErr = h.reviews.getInTx(ctx, tx, id)
						return readErr
					}))
					if !isTerminalReviewState(state) {
						if found {
							t.Fatalf("non-terminal state %s must not write a receipt", state)
						}
						return
					}
					expectedReason := deriveReasonForState(state, baseReason, ec.err)
					if state.ofSource(expectedReason) {
						if !found {
							t.Fatalf("expected receipt to be written for valid (%s, %q); syncErr=%v", state, expectedReason, syncErr)
						}
						if stored.State != state || stored.Reason != expectedReason {
							t.Fatalf("stored = (%s, %q), want (%s, %q)", stored.State, stored.Reason, state, expectedReason)
						}
					} else if found {
						t.Fatalf("invalid (%s, %q) must not be written", state, expectedReason)
					}
				})
			}
		}
	}
}
