package toolhost

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
)

// TestPythonFileReadCreditsOnlyShownLines verifies that Python file reads are
// credited as read# observations only for whole lines actually shown in the
// tool result's output, with real file line numbers and the mark cap.
func TestPythonFileReadCreditsOnlyShownLines(t *testing.T) {
	svc := bundledPythonService(t)

	runReadCase := func(t *testing.T, files map[string]string, code string) (*programtest.Fixture, *recordingSourceObserver, []tools.SourceDeliveryTag, portablepython.ToolResponse) {
		t.Helper()
		observer := &recordingSourceObserver{}
		f := programtest.New(t, programtest.Options{})
		f.Runtime.SourceObserver = observer
		runner := &portablePythonRunner{service: svc, boundary: f.Boundary, programs: f.Runtime}
		for rel, body := range files {
			full := filepath.Join(f.Dir, filepath.FromSlash(rel))
			testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(full), 0o755))
			testutil.FailErr(t, "write "+rel, os.WriteFile(full, []byte(body), 0o600))
		}
		var deliveries []tools.SourceDeliveryTag
		raw, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": code}, func(callCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			tc.Identity.ToolCallID = "call-py-read"
			tc.Effects.Out = &tools.ToolInvocationOut{}
			out, runErr := runner.Run(callCtx, args, tc)
			deliveries = append([]tools.SourceDeliveryTag(nil), tc.Effects.Out.SourceDeliveries...)
			return out, runErr
		})
		testutil.FailErr(t, "run python", err)
		var pyResp portablepython.ToolResponse
		testutil.FailErr(t, "decode python response", json.Unmarshal([]byte(raw), &pyResp))
		if pyResp.ExitCode != 0 {
			t.Fatalf("python failed: exit=%d stdout=%q stderr=%q", pyResp.ExitCode, pyResp.Stdout, pyResp.Stderr)
		}
		return f, observer, deliveries, pyResp
	}

	appGo := "package app\n\nfunc secretCheck() bool {\n\treturn true\n}\n"

	t.Run("length-only-credits-nothing", func(t *testing.T) {
		_, observer, deliveries, _ := runReadCase(t, map[string]string{"src/app.go": appGo}, `with open("src/app.go") as f: print(len(f.read()))`)
		if len(observer.records) != 0 {
			t.Fatalf("length-only read credited %d records, want 0: %+v", len(observer.records), observer.records)
		}
		if len(deliveries) != 0 {
			t.Fatalf("length-only read emitted SourceDeliveries %+v, want none", deliveries)
		}
	})

	t.Run("whole-file-credits-lines-1-to-5-and-grounds-citation", func(t *testing.T) {
		f, observer, deliveries, _ := runReadCase(t, map[string]string{"src/app.go": appGo}, `with open("src/app.go") as f: print(f.read(), end="")`)
		if len(observer.records) != 1 {
			t.Fatalf("committed %d records, want 1: %+v", len(observer.records), observer.records)
		}
		if len(deliveries) != 1 || deliveries[0].Handle != "read#1" || deliveries[0].Coverage != "src/app.go:1-5" {
			t.Fatalf("SourceDeliveries = %+v, want [read#1 src/app.go:1-5]", deliveries)
		}
		ledger := evidence.AssembleLedger(observer.records)
		roots := evidence.CitationRoots{
			Roots:        []projectroot.RootRef{{ID: "root-1", Label: "root", Path: f.Dir}},
			ActiveRootID: "root-1",
		}
		resolved := evidence.Resolve(roots, evidence.Triple{
			Path:    "src/app.go",
			Line:    4,
			Excerpt: "return true",
		}, ledger, "read#1")
		if !resolved.Verdict.Grounded() || resolved.Handle != "read#1" {
			t.Fatalf("citation resolution = %+v, want grounded on read#1", resolved)
		}
	})

	t.Run("punctuation-and-blank-lines-alone-credit-nothing", func(t *testing.T) {
		_, observer, deliveries, _ := runReadCase(t, map[string]string{"src/app.go": appGo}, `with open("src/app.go") as f:
    lines = f.readlines()
print(lines[1] + lines[4], end="")
`)
		if len(observer.records) != 0 || len(deliveries) != 0 {
			t.Fatalf("punctuation/blank-only output credited records=%+v deliveries=%+v, want none", observer.records, deliveries)
		}
	})

	t.Run("trailing-suffix-credits-nothing", func(t *testing.T) {
		// Something printed after the line (such as "# matched") no longer counts.
		_, observer, deliveries, _ := runReadCase(t, map[string]string{"src/app.go": appGo}, `with open("src/app.go") as f:
    for i, line in enumerate(f, 1):
        if "return" in line:
            print(f"src/app.go:{i}: {line.rstrip()}  # matched")
`)
		if len(observer.records) != 0 || len(deliveries) != 0 {
			t.Fatalf("trailing suffix must not credit lines, got records=%d deliveries=%+v", len(observer.records), deliveries)
		}
	})

	t.Run("run-fitting-several-places-credited-at-each", func(t *testing.T) {
		dup := "alpha\nsharedValue = 99\nbeta\nsharedValue = 99\ngamma\n"
		other := "header\nsharedValue = 99\nfooter\n"
		_, observer, deliveries, _ := runReadCase(t, map[string]string{
			"a.txt": dup,
			"b.txt": other,
		}, `with open("a.txt") as fa, open("b.txt") as fb:
    _ = fa.read()
    _ = fb.read()
print("sharedValue = 99")
`)
		if len(observer.records) != 3 || len(deliveries) != 3 {
			t.Fatalf("expected 3 credited places (a.txt:2, a.txt:4, b.txt:2), got records=%d deliveries=%+v", len(observer.records), deliveries)
		}
		want := []string{"a.txt:2", "a.txt:4", "b.txt:2"}
		for i, w := range want {
			if deliveries[i].Coverage != w {
				t.Fatalf("deliveries[%d].Coverage = %q, want %q (all=%+v)", i, deliveries[i].Coverage, w, deliveries)
			}
		}
	})

	t.Run("partial-read-credits-only-delivered-bytes", func(t *testing.T) {
		offset := strings.Index(appGo, "func secretCheck")
		_, _, deliveries, _ := runReadCase(t, map[string]string{"src/app.go": appGo}, fmt.Sprintf(`with open("src/app.go", "rb") as f:
    f.seek(%d)
    chunk = f.read().decode("utf-8")
print("package app")
print(chunk, end="")
`, offset))
		if len(deliveries) != 1 || deliveries[0].Coverage != "src/app.go:3-5" {
			t.Fatalf("partial read deliveries = %+v, want only [src/app.go:3-5]", deliveries)
		}
	})

	t.Run("mark-cap-keeps-max-source-delivery-tags", func(t *testing.T) {
		files := make(map[string]string, 20)
		for i := 1; i <= 20; i++ {
			files[fmt.Sprintf("f%02d.txt", i)] = fmt.Sprintf("unique_line_%02d\n", i)
		}
		_, _, deliveries, _ := runReadCase(t, files, `for i in range(1, 21):
    with open(f"f{i:02d}.txt") as f:
        print(f.read(), end="")
`)
		if len(deliveries) != tools.MaxSourceDeliveryTags {
			t.Fatalf("len(deliveries) = %d, want cap %d", len(deliveries), tools.MaxSourceDeliveryTags)
		}
	})
}

// TestPythonFileReadNumberedLines verifies every numbered-line output form
// (12: text, path:12: text, 12\ttext, 12 | text, and 0-based enumerate), that
// a wrong line number credits nothing, and that duplicate text credits only
// the numbered line.
func TestPythonFileReadNumberedLines(t *testing.T) {
	svc := bundledPythonService(t)

	runReadCase := func(t *testing.T, files map[string]string, code string) (*programtest.Fixture, *recordingSourceObserver, []tools.SourceDeliveryTag) {
		t.Helper()
		observer := &recordingSourceObserver{}
		f := programtest.New(t, programtest.Options{})
		f.Runtime.SourceObserver = observer
		runner := &portablePythonRunner{service: svc, boundary: f.Boundary, programs: f.Runtime}
		for rel, body := range files {
			full := filepath.Join(f.Dir, filepath.FromSlash(rel))
			testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(full), 0o755))
			testutil.FailErr(t, "write "+rel, os.WriteFile(full, []byte(body), 0o600))
		}
		var deliveries []tools.SourceDeliveryTag
		raw, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": code}, func(callCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			tc.Identity.ToolCallID = "call-py-numbered"
			tc.Effects.Out = &tools.ToolInvocationOut{}
			out, runErr := runner.Run(callCtx, args, tc)
			deliveries = append([]tools.SourceDeliveryTag(nil), tc.Effects.Out.SourceDeliveries...)
			return out, runErr
		})
		testutil.FailErr(t, "run python", err)
		var pyResp portablepython.ToolResponse
		testutil.FailErr(t, "decode python response", json.Unmarshal([]byte(raw), &pyResp))
		if pyResp.ExitCode != 0 {
			t.Fatalf("python failed: exit=%d stdout=%q stderr=%q", pyResp.ExitCode, pyResp.Stdout, pyResp.Stderr)
		}
		return f, observer, deliveries
	}

	appGo := "package app\n\nfunc secretCheck() bool {\n\treturn true\n}\n"

	forms := []struct {
		name string
		code string
	}{
		{
			name: "number-colon-space",
			code: `with open("src/app.go") as f:
    for i, line in enumerate(f, 1):
        if "return" in line:
            print(f"{i}: {line.rstrip()}")
`,
		},
		{
			name: "path-colon-number-colon-space",
			code: `with open("src/app.go") as f:
    for i, line in enumerate(f, 1):
        if "return" in line:
            print(f"src/app.go:{i}: {line.rstrip()}")
`,
		},
		{
			name: "number-tab",
			code: `with open("src/app.go") as f:
    for i, line in enumerate(f, 1):
        if "return" in line:
            print(f"{i}\t{line.rstrip()}")
`,
		},
		{
			name: "number-pipe",
			code: `with open("src/app.go") as f:
    for i, line in enumerate(f, 1):
        if "return" in line:
            print(f"{i} | {line.rstrip()}")
`,
		},
		{
			name: "enumerate-zero-based",
			code: `with open("src/app.go") as f:
    for i, line in enumerate(f):
        if "return" in line:
            print(f"{i}: {line.rstrip()}")
`,
		},
	}

	for _, form := range forms {
		t.Run(form.name, func(t *testing.T) {
			f, observer, deliveries := runReadCase(t, map[string]string{"src/app.go": appGo}, form.code)
			if len(deliveries) != 1 || deliveries[0].Handle != "read#1" || deliveries[0].Coverage != "src/app.go:4" {
				t.Fatalf("SourceDeliveries = %+v, want [read#1 src/app.go:4]", deliveries)
			}
			ledger := evidence.AssembleLedger(observer.records)
			roots := evidence.CitationRoots{
				Roots:        []projectroot.RootRef{{ID: "root-1", Label: "root", Path: f.Dir}},
				ActiveRootID: "root-1",
			}
			resolved := evidence.Resolve(roots, evidence.Triple{
				Path:    "src/app.go",
				Line:    4,
				Excerpt: "return true",
			}, ledger, "read#1")
			if !resolved.Verdict.Grounded() || resolved.Handle != "read#1" {
				t.Fatalf("citation resolution = %+v, want grounded on read#1", resolved)
			}
		})
	}

	t.Run("number-of-another-line-credits-nothing", func(t *testing.T) {
		_, observer, deliveries := runReadCase(t, map[string]string{"src/app.go": appGo}, `with open("src/app.go") as f:
    lines = f.readlines()
print(f"1: {lines[3].rstrip()}")
print(f"5: {lines[3].rstrip()}")
`)
		if len(observer.records) != 0 || len(deliveries) != 0 {
			t.Fatalf("wrong line number credited records=%d deliveries=%+v, want none", len(observer.records), deliveries)
		}
	})

	t.Run("same-text-at-two-places-credits-only-numbered-line", func(t *testing.T) {
		dup := "alpha\nsharedValue = 99\nbeta\nsharedValue = 99\ngamma\n"
		_, observer, deliveries := runReadCase(t, map[string]string{"a.txt": dup}, `with open("a.txt") as f:
    lines = f.readlines()
print(f"4: {lines[3].rstrip()}")
`)
		if len(observer.records) != 1 || len(deliveries) != 1 || deliveries[0].Coverage != "a.txt:4" {
			t.Fatalf("numbered duplicate credited records=%d deliveries=%+v, want only [a.txt:4]", len(observer.records), deliveries)
		}
	})
}

// TestPythonSourceDeliveryDoesNotReReadUnshownFiles proves that when nothing of
// a read file was shown, the ReadLineFilter skips it before any disk open.
func TestPythonSourceDeliveryDoesNotReReadUnshownFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.go")
	body := []byte("package app\n\nfunc run() int { return 7 }\n")
	testutil.FailErr(t, "write app.go", os.WriteFile(path, body, 0o600))
	sha := textfile.SHA256(body)

	log := pythondocuments.NewEvidenceLog()
	log.RecordDocumentRead(pythondocuments.DocumentReadRecord{
		OperationID: "op-1",
		Target:      pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "app.go"},
		Revision:    pythondocuments.DocumentRevision{DiskSHA256: sha},
	})
	log.RecordDocumentReadBytes("op-1", pythondocuments.ByteRange{Start: 0, End: int64(len(body))}, body)

	// Remove the file from disk to prove recordPythonSourceDeliveries does not
	// even need to open it when nothing of it is in stdout/stderr.
	testutil.FailErr(t, "remove app.go", os.Remove(path))

	groups := groupPythonReads(log.Reads(), log)
	outIdx := buildShownOutputIndex("41\n", "")
	if groups[0].filter.MayMatch(outIdx.probeHashes) {
		t.Fatalf("filter unexpectedly hit for length-only output \"41\"")
	}
}

// TestMeasurePythonReadMatchingOverRepo walks all .go files in lycaon/ and
// measures whole-line and numbered-line matching on three realistic outputs:
// length-only, verbatim match, and path:line prefixed match.
// Run with PW_MEASURE_REPO_WALK=1 to collect measurements.
func TestMeasurePythonReadMatchingOverRepo(t *testing.T) {
	if os.Getenv("PW_MEASURE_REPO_WALK") == "" {
		t.Skip("set PW_MEASURE_REPO_WALK=1 to run repository walk measurement")
	}
	root := configlayout.FindModuleRoot()
	type walkedFile struct {
		rel  string
		raw  []byte
		sha  string
		opID string
	}
	var walked []walkedFile
	log := pythondocuments.NewEvidenceLog()
	feedStart := time.Now()
	var totalBytes int64
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || filepath.Ext(p) != ".go" {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil || len(raw) == 0 {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		opID := fmt.Sprintf("op-%d", len(walked)+1)
		log.RecordDocumentRead(pythondocuments.DocumentReadRecord{
			OperationID: opID,
			Target:      pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: rel},
			Revision:    pythondocuments.DocumentRevision{DiskSHA256: "walk"},
		})
		log.RecordDocumentReadBytes(opID, pythondocuments.ByteRange{Start: 0, End: int64(len(raw))}, raw)
		walked = append(walked, walkedFile{rel: rel, raw: raw, opID: opID})
		totalBytes += int64(len(raw))
		return nil
	})
	testutil.FailErr(t, "walk repo", err)
	feedDur := time.Since(feedStart)

	groups := groupPythonReads(log.Reads(), log)
	byRel := make(map[string][]byte, len(walked))
	for _, w := range walked {
		byRel[w.rel] = w.raw
	}

	termRel := "internal/toolhost/python_terminal.go"
	termLines := strings.Split(string(byRel[termRel]), "\n")
	funcLineNum := 0
	for i, line := range termLines {
		if strings.HasPrefix(line, "func pythonEffects(") {
			funcLineNum = i + 1
			break
		}
	}
	if funcLineNum == 0 || funcLineNum >= len(termLines) {
		t.Fatalf("could not locate func pythonEffects in %s", termRel)
	}
	prefixedSample := fmt.Sprintf("%s:%d: %s\n%s:%d: %s\n",
		termRel, funcLineNum, termLines[funcLineNum-1],
		termRel, funcLineNum+1, termLines[funcLineNum],
	)

	scenarios := []struct {
		name   string
		stdout string
	}{
		{name: "summary-length-only", stdout: fmt.Sprintf("files=%d bytes=%d\n", len(walked), totalBytes)},
		{name: "verbatim-5-lines", stdout: fmt.Sprintf("package toolhost\n\n%s\n%s\n", termLines[funcLineNum-1], termLines[funcLineNum])},
		{name: "prefixed-5-lines", stdout: prefixedSample},
	}

	t.Logf("Walked %d .go files (%.2f MiB), ReadLineFilter feed time: %v", len(walked), float64(totalBytes)/(1024*1024), feedDur)
	for _, sc := range scenarios {
		start := time.Now()
		outIdx := buildShownOutputIndex(sc.stdout, "")
		filterHits := 0
		matchedFiles := 0
		matchedRuns := 0
		for _, g := range groups {
			if !g.filter.MayMatch(outIdx.probeHashes) {
				continue
			}
			filterHits++
			raw := byRel[g.rec.Target.RelPath]
			runs := matchShownSourceRuns(raw, g.ranges, outIdx.streams)
			if len(runs) > 0 {
				matchedFiles++
				matchedRuns += len(runs)
			}
		}
		dur := time.Since(start)
		t.Logf("scenario=%-20s dur=%-10v filterHits=%-5d matchedFiles=%-4d matchedRuns=%d",
			sc.name, dur, filterHits, matchedFiles, matchedRuns)
	}
}
