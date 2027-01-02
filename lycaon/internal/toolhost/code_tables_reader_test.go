package toolhost

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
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

	// 4. Path rule with Asks=true triggers FileReadReview on explicit lines query,
	// identical to cat: refuses when declined, succeeds when approved.
	baseConfigure := f.Configure
	asked := 0
	var seenReviewPaths []string
	approved := false
	f.Configure = func(tc *tools.ToolContext) {
		baseConfigure(tc)
		tc.Files.ClosedPlaces = pathrule.Close([]pathrule.Rule{{
			Below: rootDir, Pattern: "guarded.txt", Named: "guarded.txt", Asks: true,
		}})
		tc.Files.FileReadReview = func(_ context.Context, _ []pathgrant.Path, reads tools.FileReads) error {
			seenReviewPaths = append(seenReviewPaths, reads.Paths...)
			if slices.ContainsFunc(reads.Paths, func(p string) bool { return filepath.Base(p) == "guarded.txt" }) {
				asked++
				if !approved {
					return &toolrejection.ToolReject{Code: policycode.ApprovalDenied, Data: map[string]any{"path": secretPath}}
				}
			}
			return nil
		}
	}
	// Declined -> refused with ApprovalDenied, no secret text leaked.
	rawDeclined, errDeclined := f.Call(t, t.Context(), `sqlite3 -readonly "$db/root.db" "SELECT text FROM lines WHERE path = 'guarded.txt'"`)
	if asked == 0 {
		t.Fatalf("expected FileReadReview approval question for guarded.txt (seen=%v raw=%q err=%v)", seenReviewPaths, rawDeclined, errDeclined)
	}
	if strings.Contains(rawDeclined, "top-secret-line") {
		t.Fatalf("declined path leaked text: %q", rawDeclined)
	}
	if reject := toolrejection.AsToolReject(errDeclined); reject == nil || reject.Code != policycode.ApprovalDenied {
		t.Fatalf("declined err = %v (reject=%+v), want ApprovalDenied", errDeclined, reject)
	}

	// Approved -> succeeds and returns the line.
	approved = true
	outApproved, _ := runRecordsCommand(t, f, `sqlite3 -readonly "$db/root.db" "SELECT text FROM lines WHERE path = 'guarded.txt'"`)
	if !strings.Contains(outApproved.Stdout, "top-secret-line") {
		t.Fatalf("approved stdout = %q, want top-secret-line", outApproved.Stdout)
	}

	// 5. Path rule with Asks=false leaves guarded.txt out of unscoped scans and records LeftOut.
	var lastOut *tools.ToolInvocationOut
	f.Configure = func(tc *tools.ToolContext) {
		baseConfigure(tc)
		lastOut = tc.Effects.Out
		tc.Files.ClosedPlaces = pathrule.Close([]pathrule.Rule{{
			Below: rootDir, Pattern: "guarded.txt", Named: "guarded.txt", Asks: false,
		}})
	}
	rawDenied, errDenied := f.Call(t, t.Context(), `sqlite3 -readonly "$db/root.db" "SELECT path, text FROM lines"`)
	testutil.FailErr(t, "unscoped lines with closed path", errDenied)
	var deniedOutcome command.ProgramOutcome
	testutil.FailErr(t, "decode outcome", json.Unmarshal([]byte(rawDenied), &deniedOutcome))
	if strings.Contains(deniedOutcome.Stdout, "top-secret-line") {
		t.Fatalf("closed path leaked in unscoped scan: %q", deniedOutcome.Stdout)
	}
	if lastOut == nil || len(lastOut.Facts.LeftOut) == 0 {
		t.Fatalf("expected LeftOut to record guarded.txt, got %+v", lastOut)
	}
}
