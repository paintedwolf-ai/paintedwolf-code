package toolhost

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// Reading text through lines, definitions.body, and files.content goes through
// the same file reader as cat: same citable line handles, same path-rule
// approval questions and denials, and same read receipts.
func TestCodeTablesShareFileReaderWithCat(t *testing.T) {
	f, _, _, _ := recordsFixture(t, []string{"root"})
	rootDir := f.Dir

	src := "package sample\n\nfunc Hello() string {\n\treturn \"hi\"\n}\n"
	testutil.FailErr(t, "write sample.go", os.WriteFile(filepath.Join(rootDir, "sample.go"), []byte(src), 0o600))
	secretPath := filepath.Join(rootDir, "guarded.txt")
	testutil.FailErr(t, "write guarded.txt", os.WriteFile(secretPath, []byte("top-secret-line\n"), 0o600))

	// 1. Reading lines produces citable line handles covering sample.go:1-5.
	out, delivered := runRecordsCommand(t, f, `sqlite3 -readonly "$db/root.db" "SELECT path, line, text FROM lines WHERE path = 'sample.go'"`)
	if !strings.Contains(out.Stdout, "sample.go|3|func Hello() string {") {
		t.Fatalf("lines stdout missing expected line: %q", out.Stdout)
	}
	foundSample := false
	for _, rec := range delivered {
		if rec.Kind == evidence.SourceDeliveryKind && rec.SourceDelivery != nil && rec.Path == "sample.go" {
			if rec.SourceDelivery.StartLine == 1 && rec.SourceDelivery.EndLine == 5 {
				foundSample = true
			}
		}
	}
	if !foundSample {
		t.Fatalf("lines query did not produce citable handle for sample.go:1-5; got %+v", delivered)
	}

	// 2. Reading definitions.body and file_version produces citable handle and exact body.
	outDef, deliveredDef := runRecordsCommand(t, f, `sqlite3 -readonly "$db/root.db" "SELECT name, file_version, body FROM definitions WHERE name = 'Hello'"`)
	if !strings.Contains(outDef.Stdout, "func Hello() string {") {
		t.Fatalf("definitions.body stdout = %q", outDef.Stdout)
	}
	foundDef := false
	for _, rec := range deliveredDef {
		if rec.Kind == evidence.SourceDeliveryKind && rec.SourceDelivery != nil && rec.Path == "sample.go" {
			foundDef = true
		}
	}
	if !foundDef {
		t.Fatalf("definitions.body did not produce citable handle for sample.go; got %+v", deliveredDef)
	}

	// 3. Reading files.content produces citable handle and full content.
	outFile, deliveredFile := runRecordsCommand(t, f, `sqlite3 -readonly "$db/root.db" "SELECT path, content FROM files WHERE path = 'sample.go'"`)
	if !strings.Contains(outFile.Stdout, "package sample") {
		t.Fatalf("files.content stdout = %q", outFile.Stdout)
	}
	foundFile := false
	for _, rec := range deliveredFile {
		if rec.Kind == evidence.SourceDeliveryKind && rec.SourceDelivery != nil && rec.Path == "sample.go" {
			foundFile = true
		}
	}
	if !foundFile {
		t.Fatalf("files.content did not produce citable handle for sample.go; got %+v", deliveredFile)
	}

	// 4. Path rule with Asks=false leaves guarded.txt out of both unscoped and
	// explicit reads through databaseOpenText (shared with cat) and records LeftOut.
	revisions := native.ExecutionRevisions{Boundary: f.Runtime.Boundary}
	deniedTC := tools.ToolContext{
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "r1", Label: "root", Path: rootDir, IsPrimary: true}},
			ActiveRootID: "r1",
		},
	}
	deniedTC.Identity.Agent = "fixture"
	deniedTC.Effects.Out = &tools.ToolInvocationOut{}
	deniedTC.Files.ClosedPlaces = pathrule.Close([]pathrule.Rule{{
		Below: rootDir, Pattern: "guarded.txt", Named: "guarded.txt", Asks: false,
	}})
	for _, explicit := range []bool{false, true} {
		deniedTC.Effects.Out = &tools.ToolInvocationOut{}
		deniedOpen := databaseOpenText(revisions, deniedTC)
		_, ok, omitted, err := deniedOpen(t.Context(), secretPath, "guarded.txt", explicit)
		testutil.FailErr(t, "closed path openText", err)
		if ok || !omitted {
			t.Fatalf("explicit=%v: closed path ok=%v omitted=%v, want ok=false omitted=true", explicit, ok, omitted)
		}
		if len(deniedTC.Effects.Out.Facts.LeftOut) != 1 {
			t.Fatalf("explicit=%v: expected LeftOut to record guarded.txt, got %+v", explicit, deniedTC.Effects.Out.Facts.LeftOut)
		}
	}

	// 5. Path rule with Asks=true triggers FileReadReview on explicit reads
	// through databaseOpenText (the ExecutionRevisions reader shared with cat):
	// refuses when declined, succeeds when approved.
	asked := 0
	approved := false
	tc := tools.ToolContext{
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "r1", Label: "root", Path: rootDir, IsPrimary: true}},
			ActiveRootID: "r1",
		},
	}
	tc.Identity.Agent = "fixture"
	tc.Effects.Out = &tools.ToolInvocationOut{}
	tc.Files.ClosedPlaces = pathrule.Close([]pathrule.Rule{{
		Below: rootDir, Pattern: "guarded.txt", Named: "guarded.txt", Asks: true,
	}})
	tc.Files.FileReadReview = func(_ context.Context, _ []pathgrant.Path, reads tools.FileReads) error {
		if slices.ContainsFunc(reads.Paths, func(p string) bool { return filepath.Base(p) == "guarded.txt" }) {
			asked++
			if !approved {
				return &toolrejection.ToolReject{Code: policycode.ApprovalDenied, Data: map[string]any{"path": secretPath}}
			}
		}
		return nil
	}
	openText := databaseOpenText(revisions, tc)

	_, ok, _, err := openText(t.Context(), secretPath, "guarded.txt", true)
	if asked == 0 {
		t.Fatal("expected FileReadReview approval question for guarded.txt")
	}
	if ok {
		t.Fatal("declined read must not return file content")
	}
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.ApprovalDenied {
		t.Fatalf("declined err = %v, want ApprovalDenied", err)
	}

	approved = true
	tf, ok, _, err := openText(t.Context(), secretPath, "guarded.txt", true)
	testutil.FailErr(t, "approved openText", err)
	if !ok || tf.Reader == nil {
		t.Fatal("approved openText did not open file")
	}
	data, readErr := io.ReadAll(tf.Reader)
	_ = tf.Reader.Close()
	testutil.FailErr(t, "read approved file", readErr)
	if string(data) != "top-secret-line\n" {
		t.Fatalf("approved content = %q, want top-secret-line\\n", string(data))
	}
}

// Per-row handle binding for lines, definitions.body, and files.content:
// ORDER BY line, ORDER BY line DESC, ORDER BY text, duplicate lines (}, blank,
// return nil), joins, and LIMIT must bind every emitted row to its own exact
// source range, never to whatever the cursor read last.
func TestCodeTablesPerRowHandleBinding(t *testing.T) {
	f, _, _, _ := recordsFixture(t, []string{"root"})
	rootDir := f.Dir

	dupSrc := "package dup\n\nfunc First() error {\n\treturn nil\n}\n\nfunc Second() error {\n\treturn nil\n}\n"
	otherSrc := "package dup\n\nfunc Third() error {\n\treturn nil\n}\n"
	testutil.FailErr(t, "write dup.go", os.WriteFile(filepath.Join(rootDir, "dup.go"), []byte(dupSrc), 0o600))
	testutil.FailErr(t, "write other.go", os.WriteFile(filepath.Join(rootDir, "other.go"), []byte(otherSrc), 0o600))

	coveredLines := func(delivered []evidence.Record, path string) map[int]bool {
		got := map[int]bool{}
		for _, rec := range delivered {
			if rec.Kind != evidence.SourceDeliveryKind || rec.SourceDelivery == nil || rec.Path != path {
				continue
			}
			for ln := rec.SourceDelivery.StartLine; ln <= rec.SourceDelivery.EndLine; ln++ {
				got[ln] = true
			}
		}
		return got
	}

	requireAllLines := func(t *testing.T, label string, delivered []evidence.Record, path string, want []int) {
		t.Helper()
		got := coveredLines(delivered, path)
		for _, ln := range want {
			if !got[ln] {
				t.Fatalf("%s: missing citable handle for %s:%d (covered=%v)", label, path, ln, got)
			}
		}
		if len(got) != len(want) {
			t.Fatalf("%s: covered lines for %s = %v, want exactly %v", label, path, got, want)
		}
	}

	allDup := []int{1, 2, 3, 4, 5, 6, 7, 8, 9}
	allOther := []int{1, 2, 3, 4, 5}

	// 1. ORDER BY line (streamed)
	_, d1 := runRecordsCommand(t, f, `sqlite3 -readonly "$db/root.db" "SELECT line, text FROM lines WHERE path = 'dup.go' ORDER BY line"`)
	requireAllLines(t, "ORDER BY line", d1, "dup.go", allDup)

	// 2. ORDER BY line DESC (buffered sort by SQLite, with duplicate }, blank, return nil)
	_, d2 := runRecordsCommand(t, f, `sqlite3 -readonly "$db/root.db" "SELECT line, text FROM lines WHERE path = 'dup.go' ORDER BY line DESC"`)
	requireAllLines(t, "ORDER BY line DESC", d2, "dup.go", allDup)

	// 3. ORDER BY text (equal lines grouped together)
	_, d3 := runRecordsCommand(t, f, `sqlite3 -readonly "$db/root.db" "SELECT path, line, text FROM lines WHERE path = 'dup.go' ORDER BY text"`)
	requireAllLines(t, "ORDER BY text", d3, "dup.go", allDup)

	// 4. JOIN + ORDER BY text
	_, d4 := runRecordsCommand(t, f, `sqlite3 -readonly "$db/root.db" "SELECT l.path, l.line, l.text FROM files f JOIN lines l ON l.path = f.path WHERE f.path IN ('dup.go', 'other.go') ORDER BY l.text"`)
	requireAllLines(t, "JOIN dup.go", d4, "dup.go", allDup)
	requireAllLines(t, "JOIN other.go", d4, "other.go", allOther)

	// 5. ORDER BY line DESC LIMIT 3 -> ONLY lines 7, 8, 9
	_, d5 := runRecordsCommand(t, f, `sqlite3 -readonly "$db/root.db" "SELECT line, text FROM lines WHERE path = 'dup.go' ORDER BY line DESC LIMIT 3"`)
	requireAllLines(t, "ORDER BY line DESC LIMIT 3", d5, "dup.go", []int{7, 8, 9})

	// 6. definitions.body: ORDER BY name DESC, ORDER BY body, JOIN + LIMIT
	_, d6 := runRecordsCommand(t, f, `sqlite3 -readonly "$db/root.db" "SELECT id, name, body FROM definitions WHERE path = 'dup.go' AND kind = 'function' ORDER BY name DESC"`)
	requireAllLines(t, "definitions ORDER BY name DESC", d6, "dup.go", []int{3, 4, 5, 7, 8, 9})

	_, d7 := runRecordsCommand(t, f, `sqlite3 -readonly "$db/root.db" "SELECT path, line, name, body FROM definitions WHERE path = 'dup.go' AND kind = 'function' ORDER BY body"`)
	requireAllLines(t, "definitions ORDER BY body", d7, "dup.go", []int{3, 4, 5, 7, 8, 9})

	_, d8 := runRecordsCommand(t, f, `sqlite3 -readonly "$db/root.db" "SELECT d.id, d.name, d.body FROM files f JOIN definitions d ON d.path = f.path WHERE f.path IN ('dup.go', 'other.go') AND d.kind = 'function' ORDER BY d.name DESC LIMIT 2"`)
	// Top 2 by name DESC: Third (other.go:3-5) and Second (dup.go:7-9)
	requireAllLines(t, "definitions JOIN LIMIT other.go", d8, "other.go", []int{3, 4, 5})
	requireAllLines(t, "definitions JOIN LIMIT dup.go", d8, "dup.go", []int{7, 8, 9})

	// 7. files.content: ORDER BY path DESC, ORDER BY content LIMIT 1
	_, d9 := runRecordsCommand(t, f, `sqlite3 -readonly "$db/root.db" "SELECT path, content FROM files WHERE path IN ('dup.go', 'other.go') ORDER BY path DESC"`)
	requireAllLines(t, "files ORDER BY path DESC dup.go", d9, "dup.go", allDup)
	requireAllLines(t, "files ORDER BY path DESC other.go", d9, "other.go", allOther)

	_, d10 := runRecordsCommand(t, f, `sqlite3 -readonly "$db/root.db" "SELECT path, content FROM files WHERE path IN ('dup.go', 'other.go') ORDER BY path DESC LIMIT 1"`)
	requireAllLines(t, "files ORDER BY path DESC LIMIT 1", d10, "other.go", allOther)
	if got := coveredLines(d10, "dup.go"); len(got) != 0 {
		t.Fatalf("files LIMIT 1 should not cite dup.go, got %v", got)
	}
}

// Named paths are ONLY literal path = '...' or path IN ('a','b') in the SQL
// statement. A path coming from a JOIN is a walk: it must leave out asking or
// closed files and mark the answer incomplete instead of prompting or refusing.
func TestCodeTablesNamedPathsVsJoinWalk(t *testing.T) {
	f, _, _, _ := recordsFixture(t, []string{"root"})
	rootDir := f.Dir

	testutil.FailErr(t, "write open.go", os.WriteFile(filepath.Join(rootDir, "open.go"), []byte("package open\n\nfunc Open() {}\n"), 0o600))
	guardedPath := filepath.Join(rootDir, "guarded.go")
	testutil.FailErr(t, "write guarded.go", os.WriteFile(guardedPath, []byte("package guarded\n\nfunc Guarded() {}\n"), 0o600))

	asked := 0
	approved := false
	f.Runtime.Executor.Boundary.SetPathRulesSource(func(context.Context, hitl.ActionScope) []pathrule.Rule {
		return []pathrule.Rule{{
			Below: rootDir, Pattern: "guarded.go", Named: "guarded.go", Asks: true,
		}}
	})
	f.Runtime.Executor.Approvals.SetCheckpointManager(t.Context(), nil, &codeTablesReadGate{
		ApprovalGate: settings.NewBypassApprovalGate(),
		guarded:      guardedPath,
		asked:        &asked,
		approved:     &approved,
	})

	// 1. JOIN walk against lines: must NOT ask or refuse; leaves out guarded.go and reports incomplete.
	raw, err := f.Call(t, t.Context(), `sqlite3 -readonly "$db/root.db" "SELECT l.path, l.line, l.text FROM files f JOIN lines l ON l.path = f.path WHERE f.path IN ('open.go', 'guarded.go')"`)
	testutil.FailErr(t, "join lines walk", err)
	var out command.ProgramOutcome
	testutil.FailErr(t, "decode outcome", json.Unmarshal([]byte(raw), &out))
	if asked != 0 {
		t.Fatalf("JOIN walk prompted approval gate %d times, want 0", asked)
	}
	if !strings.Contains(out.Stdout, "open.go|1|package open") {
		t.Fatalf("JOIN walk missing open.go rows: %q", out.Stdout)
	}
	if strings.Contains(out.Stdout, "guarded.go") {
		t.Fatalf("JOIN walk must leave out guarded.go, got: %q", out.Stdout)
	}
	if !strings.Contains(out.Stderr, "incomplete_evidence=true") {
		t.Fatalf("JOIN walk leaving out guarded.go must report incomplete_evidence=true, stderr=%q", out.Stderr)
	}

	// 2. JOIN walk against files.content: must NOT ask or refuse.
	asked = 0
	raw, err = f.Call(t, t.Context(), `sqlite3 -readonly "$db/root.db" "SELECT f.path, f.content FROM files f JOIN files f2 ON f.path = f2.path WHERE f.path IN ('open.go', 'guarded.go')"`)
	testutil.FailErr(t, "join files.content walk", err)
	testutil.FailErr(t, "decode outcome", json.Unmarshal([]byte(raw), &out))
	if asked != 0 {
		t.Fatalf("files.content JOIN walk prompted approval gate %d times, want 0", asked)
	}
	if strings.Contains(out.Stdout, "func Guarded") {
		t.Fatalf("files.content JOIN walk must leave out guarded.go content, got: %q", out.Stdout)
	}

	// 3. Literal path = 'guarded.go': MUST ask and refuse when declined.
	asked = 0
	raw, err = f.Call(t, t.Context(), `sqlite3 -readonly "$db/root.db" "SELECT line, text FROM lines WHERE path = 'guarded.go'"`)
	testutil.FailErr(t, "literal path call", err)
	testutil.FailErr(t, "decode outcome", json.Unmarshal([]byte(raw), &out))
	if asked == 0 {
		t.Fatal("literal path = 'guarded.go' did not prompt approval gate")
	}
	if out.Status == 0 || out.StopCode != policycode.ApprovalDenied.String() || strings.Contains(out.Stdout, "Guarded") {
		t.Fatalf("literal path = 'guarded.go' outcome = (status=%d stop=%q stdout=%q), want ApprovalDenied", out.Status, out.StopCode, out.Stdout)
	}

	// 4. Literal path IN ('open.go', 'guarded.go'): MUST ask and refuse when declined, succeed when approved.
	asked = 0
	raw, err = f.Call(t, t.Context(), `sqlite3 -readonly "$db/root.db" "SELECT path, line, text FROM lines WHERE path IN ('open.go', 'guarded.go')"`)
	testutil.FailErr(t, "literal path IN call", err)
	testutil.FailErr(t, "decode outcome", json.Unmarshal([]byte(raw), &out))
	if asked == 0 {
		t.Fatal("literal path IN ('open.go', 'guarded.go') did not prompt approval gate")
	}
	if out.Status == 0 || out.StopCode != policycode.ApprovalDenied.String() || strings.Contains(out.Stdout, "Guarded") {
		t.Fatalf("literal path IN (...) outcome = (status=%d stop=%q stdout=%q), want ApprovalDenied", out.Status, out.StopCode, out.Stdout)
	}

	approved = true
	asked = 0
	outOK, _ := runRecordsCommand(t, f, `sqlite3 -readonly "$db/root.db" "SELECT path, line, text FROM lines WHERE path IN ('open.go', 'guarded.go')"`)
	if asked == 0 {
		t.Fatal("approved path IN (...) did not consult approval gate")
	}
	if !strings.Contains(outOK.Stdout, "open.go|1|package open") || !strings.Contains(outOK.Stdout, "guarded.go|1|package guarded") {
		t.Fatalf("approved path IN (...) stdout = %q", outOK.Stdout)
	}
}

type codeTablesReadGate struct {
	hitl.ApprovalGate
	guarded  string
	asked    *int
	approved *bool
}

func (g *codeTablesReadGate) ReadHolds(context.Context, hitl.ProposedAction) *hitl.ReadHolds {
	return &hitl.ReadHolds{
		Ruled: true,
		Of: func(file hitl.FoundFile) (hitl.HeldRead, bool) {
			if file.Path == g.guarded || file.Entry == g.guarded {
				return hitl.HeldRead{Rule: "guarded.go"}, true
			}
			return hitl.HeldRead{}, false
		},
	}
}

func (g *codeTablesReadGate) Evaluate(_ context.Context, action hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	if slices.Contains(action.Invocation.Files, g.guarded) {
		*g.asked++
		if !*g.approved {
			return &hitl.ApprovalResult{Denied: true, DenyCode: policycode.ApprovalDenied}, nil
		}
	}
	return &hitl.ApprovalResult{}, nil
}

// definitions.body works accurately on an unsaved editor draft whose bytes
// match the analyzed draft version.
func TestCodeTablesDefinitionsBodyUnsavedDraft(t *testing.T) {
	f, _, _, _ := recordsFixture(t, []string{"root"})
	rootDir := f.Dir

	diskPath := filepath.Join(rootDir, "draft.go")
	testutil.FailErr(t, "write draft.go", os.WriteFile(diskPath, []byte("package draft\n\nfunc DiskOnly() {}\n"), 0o600))

	docs := newStubEditorDocs()
	draftText := "package draft\n\nfunc DraftFn() string {\n\treturn \"unsaved\"\n}\n"
	docs.addOpen("r1", "draft.go", diskPath, "doc-draft", draftText)
	// Make it an unsaved draft (IsItsFile=false, BaseSHA256 = disk file hash).
	diskBytes, err := os.ReadFile(diskPath)
	testutil.FailErr(t, "read disk draft.go", err)
	docs.docs["r1/draft.go"].BaseSHA256 = textfile.SHA256(diskBytes)
	docs.docs["r1/draft.go"].SHA256 = textfile.SHA256([]byte(draftText))
	docs.docs["r1/draft.go"].IsItsFile = false

	prevCfg := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		prevCfg(tc)
		tc.Source.EditorDocuments = docs
	}

	out, _ := runRecordsCommand(t, f, `sqlite3 -readonly "$db/root.db" "SELECT name, body FROM definitions WHERE path = 'draft.go' AND name = 'DraftFn'"`)
	if !strings.Contains(out.Stdout, `func DraftFn() string {`) || !strings.Contains(out.Stdout, `return "unsaved"`) {
		t.Fatalf("definitions.body on unsaved draft stdout = %q", out.Stdout)
	}
}
