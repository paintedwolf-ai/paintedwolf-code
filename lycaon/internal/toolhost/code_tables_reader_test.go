package toolhost

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// Reading text through lines, definitions.body, and files.content goes through
// the same file reader as cat: same citable line handles, same path-rule
// approval questions and denials, and same read receipts.
func TestCodeTablesShareFileReaderWithCat(t *testing.T) {
	f, _, _, _ := recordsFixture(t, []string{"root"})
	rootDir := f.Root

	src := "package sample\n\nfunc Hello() string {\n\treturn \"hi\"\n}\n"
	testutil.FailErr(t, "write sample.go", os.WriteFile(filepath.Join(rootDir, "sample.go"), []byte(src), 0o600))
	secretPath := filepath.Join(rootDir, "guarded.txt")
	testutil.FailErr(t, "write guarded.txt", os.WriteFile(secretPath, []byte("top-secret-line\n"), 0o600))

	// 1. Reading lines produces citable line handles covering sample.go:1-5.
	out, delivered := runRecordsCommand(t, f, `sqlite3 -readonly "$db/root.db" "SELECT path, line, text FROM lines WHERE path = 'sample.go'"`)
	if out.ExitCode != 0 {
		t.Fatalf("lines query exit=%d stdout=%q stderr=%q", out.ExitCode, out.Stdout, out.Stderr)
	}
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
	if outDef.ExitCode != 0 {
		t.Fatalf("definitions.body exit=%d stdout=%q stderr=%q", outDef.ExitCode, outDef.Stdout, outDef.Stderr)
	}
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
	if outFile.ExitCode != 0 {
		t.Fatalf("files.content exit=%d stdout=%q stderr=%q", outFile.ExitCode, outFile.Stdout, outFile.Stderr)
	}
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
	approved := false
	f.Configure = func(tc *tools.ToolContext) {
		baseConfigure(tc)
		tc.Files.ClosedPlaces = pathrule.Close([]pathrule.Rule{{
			Below: rootDir, Pattern: "guarded.txt", Named: "guarded.txt", Asks: true,
		}})
		tc.Files.FileReadReview = func(_ context.Context, path string) error {
			if path == secretPath {
				asked++
				if !approved {
					return &toolrejection.ToolReject{Code: policycode.ApprovalDenied, Data: map[string]any{"path": path}}
				}
			}
			return nil
		}
	}
	// Declined -> refused with ApprovalDenied, no secret text leaked.
	resDeclined := f.Run(t, `sqlite3 -readonly "$db/root.db" "SELECT text FROM lines WHERE path = 'guarded.txt'"`)
	if asked == 0 {
		t.Fatal("expected FileReadReview approval question for guarded.txt")
	}
	if strings.Contains(resDeclined.Stdout, "top-secret-line") {
		t.Fatalf("declined path leaked text: %q", resDeclined.Stdout)
	}
	if resDeclined.Reject == nil || resDeclined.Reject.Code != policycode.ApprovalDenied {
		t.Fatalf("declined reject = %+v, want ApprovalDenied", resDeclined.Reject)
	}

	// Approved -> succeeds and returns the line.
	approved = true
	resApproved := f.Run(t, `sqlite3 -readonly "$db/root.db" "SELECT text FROM lines WHERE path = 'guarded.txt'"`)
	if resApproved.Reject != nil || resApproved.ExitCode != 0 {
		t.Fatalf("approved query failed: reject=%+v exit=%d stderr=%q", resApproved.Reject, resApproved.ExitCode, resApproved.Stderr)
	}
	if !strings.Contains(resApproved.Stdout, "top-secret-line") {
		t.Fatalf("approved stdout = %q, want top-secret-line", resApproved.Stdout)
	}

	// 5. Path rule with Asks=false leaves guarded.txt out of unscoped scans and records LeftOut.
	f.Configure = func(tc *tools.ToolContext) {
		baseConfigure(tc)
		tc.Files.ClosedPlaces = pathrule.Close([]pathrule.Rule{{
			Below: rootDir, Pattern: "guarded.txt", Named: "guarded.txt", Asks: false,
		}})
	}
	resDenied := f.Run(t, `sqlite3 -readonly "$db/root.db" "SELECT path, text FROM lines"`)
	if strings.Contains(resDenied.Stdout, "top-secret-line") {
		t.Fatalf("closed path leaked in unscoped scan: %q", resDenied.Stdout)
	}
	if resDenied.Out == nil || len(resDenied.Out.Facts.LeftOut) == 0 {
		t.Fatalf("expected LeftOut to record guarded.txt, got %+v", resDenied.Out)
	}
}
