package external

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// scannerReport is one document a scanner can leave behind.
type scannerReport struct {
	name string
	body string
	// findings is how many problems the document names.
	findings int
	// finished reports that the document describes a completed analysis.
	finished bool
}

const sarifDriver = `"tool":{"driver":{"name":"fixture"}}`

const (
	sarifNamedResult    = `{"ruleId":"r1","message":{"text":"first"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"a.go"},"region":{"startLine":1}}}]}`
	sarifNamelessResult = `{"message":{"text":"second"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"b.go"},"region":{"startLine":2}}}]}`
)

func sarifReports() []scannerReport {
	out := []scannerReport{
		{name: "empty document", body: `{}`},
		{name: "null document", body: `null`},
		{name: "null runs", body: `{"runs":null}`},
		{name: "no runs", body: `{"runs":[]}`},
		{name: "absent results", body: `{"runs":[{` + sarifDriver + `}]}`},
		{name: "null results", body: `{"runs":[{` + sarifDriver + `,"results":null}]}`},
	}
	invocations := []struct {
		name, body string
		finished   bool
	}{
		{name: "no invocation", finished: true},
		{name: "successful", body: `{"executionSuccessful":true}`, finished: true},
		{name: "failed", body: `{"executionSuccessful":false}`},
		{name: "execution error", body: `{"executionSuccessful":true,"toolExecutionNotifications":[{"level":"error","message":{"text":"x"}}]}`},
		{name: "execution warning", body: `{"executionSuccessful":true,"toolExecutionNotifications":[{"level":"warning","message":{"text":"x"}}]}`},
		{name: "unrated notification", body: `{"executionSuccessful":true,"toolExecutionNotifications":[{"message":{"text":"x"}}]}`},
		{name: "configuration error", body: `{"executionSuccessful":true,"toolConfigurationNotifications":[{"level":"error","message":{"text":"x"}}]}`},
		{name: "note", body: `{"executionSuccessful":true,"toolExecutionNotifications":[{"level":"note","message":{"text":"x"}}]}`, finished: true},
	}
	for _, invocation := range invocations {
		for findings, results := range []string{``, sarifNamedResult, sarifNamedResult + `,` + sarifNamelessResult} {
			out = append(out, scannerReport{
				name:     fmt.Sprintf("%s with %d findings", invocation.name, findings),
				body:     `{"runs":[{` + sarifDriver + `,"invocations":[` + invocation.body + `],"results":[` + results + `]}]}`,
				findings: findings, finished: invocation.finished,
			})
		}
	}
	return out
}

func findingsJSONReports() []scannerReport {
	row := `{"rule_id":"r1","level":"high","message":"first","locations":[{"uri":"a.go","start_line":1}]}`
	nameless := `{"level":"high","message":"second","locations":[{"uri":"b.go","start_line":2}]}`
	return []scannerReport{
		{name: "empty document", body: `{}`},
		{name: "null findings", body: `{"format":1,"findings":null}`},
		{name: "clean", body: `{"format":1,"findings":[]}`, finished: true},
		{name: "one finding", body: `{"format":1,"findings":[` + row + `]}`, findings: 1, finished: true},
		{name: "a finding without a rule", body: `{"format":1,"findings":[` + row + `,` + nameless + `]}`, findings: 2, finished: true},
		{name: "only a finding without a rule", body: `{"format":1,"findings":[` + nameless + `]}`, findings: 1, finished: true},
	}
}

func mappedReports() []scannerReport {
	row := `{"id":"r1","level":"high","path":"a.go"}`
	nameless := `{"level":"high","path":"b.go"}`
	return []scannerReport{
		{name: "empty document", body: `{}`},
		{name: "null items", body: `{"items":null}`},
		{name: "items that are no objects", body: `{"items":["a"]}`},
		{name: "clean", body: `{"items":[]}`, finished: true},
		{name: "one finding", body: `{"items":[` + row + `]}`, findings: 1, finished: true},
		{name: "a finding without a rule", body: `{"items":[` + row + `,` + nameless + `]}`, findings: 2, finished: true},
		{name: "only a finding without a rule", body: `{"items":[` + nameless + `]}`, findings: 1, finished: true},
	}
}

// gosecReports are in the shape gosec v2.31.0 writes.
func gosecReports() []scannerReport {
	row := `{"severity":"HIGH","rule_id":"r1","details":"first","file":"a.go","line":"1-3","column":"2"}`
	nameless := `{"severity":"LOW","details":"second","file":"b.go","line":"2","column":"1"}`
	problem := `{"a.go":[{"line":1,"column":1,"error":"x"}]}`
	return []scannerReport{
		{name: "empty document", body: `{}`},
		{name: "null document", body: `null`},
		{name: "no issue list", body: `{"Golang errors":{}}`},
		{name: "no error list", body: `{"Issues":[]}`},
		{name: "null lists", body: `{"Golang errors":null,"Issues":null}`},
		{name: "null error list", body: `{"Golang errors":null,"Issues":[]}`},
		{name: "null issue list", body: `{"Golang errors":{},"Issues":null}`},
		{name: "clean", body: `{"Golang errors":{},"Issues":[]}`, finished: true},
		{name: "one finding", body: `{"Golang errors":{},"Issues":[` + row + `]}`, findings: 1, finished: true},
		{name: "a finding without a rule", body: `{"Golang errors":{},"Issues":[` + row + `,` + nameless + `]}`, findings: 2, finished: true},
		{name: "an error", body: `{"Golang errors":` + problem + `,"Issues":[]}`},
		{name: "an error and a finding", body: `{"Golang errors":` + problem + `,"Issues":[` + row + `]}`, findings: 1},
	}
}

const endingsMapper = `id: endings
stdout_format: json
items_path: /items
fields:
  rule_id: /id
  level: /level
  uri: /path
`

// TestScannerEndingsNeverPassForClean runs every catalogued scanner, and one
// undeclared scanner per admitted parser, through every document it can leave
// behind and every exit it can end with.
func TestScannerEndingsNeverPassForClean(t *testing.T) {
	bin, configDir, projectDir := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	mappers := filepath.Dir(scanoutput.MapperPath(configDir, "endings"))
	testutil.FailErr(t, "create mapper directory", os.MkdirAll(mappers, 0o700))
	testutil.FailErr(t, "write mapper", os.WriteFile(scanoutput.MapperPath(configDir, "endings"), []byte(endingsMapper), 0o600))
	// The report is placed where the scanner's own command asks for it.
	script := `#!/bin/sh
read -r code < "$0.exit"
next=
for arg in "$@"; do
  if [ -n "$next" ]; then cat "$0.report" > "$arg"; written=1; next=; fi
  case "$arg" in --report-path) next=1 ;; esac
done
[ -n "$written" ] || cat "$0.report"
cat "$0.errors" >&2
exit "$code"
`

	reports := map[string][]scannerReport{
		scanoutput.OutputParserSARIF:        sarifReports(),
		scanoutput.OutputParserFindingsJSON: findingsJSONReports(),
		scanoutput.OutputParserMapJSON:      mappedReports(),
		scanoutput.OutputParserGosecJSON:    gosecReports(),
	}
	catalog, err := scancatalog.LoadScannerCatalog()
	testutil.FailErr(t, "load scanner catalog", err)
	var entries []scancatalog.ScannerEntry
	for _, definition := range catalog.Entries() {
		entry, ok := catalog.ScannerEntryFor(definition.ID)
		if !ok {
			t.Fatalf("catalog lost %q", definition.ID)
		}
		entries = append(entries, entry)
	}
	for parser := range reports {
		if !scanoutput.IsUserExternalParserAllowed(parser) {
			t.Fatalf("parser %q is not open to user scanners", parser)
		}
		entry := scancatalog.ScannerEntry{
			ID: "undeclared", Driver: scancatalog.DriverExternal, Categories: []string{"sast", "security"},
			Command: []string{"undeclared-" + strings.ReplaceAll(parser, "/", "-"), scancatalog.ArgTokenScanTarget}, OutputParser: parser,
		}
		if parser == scanoutput.OutputParserMapJSON {
			entry.MapperID = "endings"
		}
		entries = append(entries, entry)
	}

	// Scanners of one command share its fixture files, so they take turns.
	turns := map[string][]func(){}
	for _, entry := range entries {
		command := filepath.Join(bin, entry.Command[0])
		testutil.FailErr(t, "install fixture scanner", os.WriteFile(command, []byte(script), 0o700)) // #nosec G306 -- the fixture is executed
		scanner, err := NewScanner(entry, projectDir, configDir, "")
		testutil.FailErr(t, "construct "+entry.ID, err)
		turns[command] = append(turns[command], func() {
			checkScannerEndings(t, entry, scanner, command, projectDir, reports[entry.OutputParser])
		})
	}
	var scanners sync.WaitGroup
	for _, checks := range turns {
		scanners.Go(func() {
			for _, check := range checks {
				check()
			}
		})
	}
	scanners.Wait()
}

func checkScannerEndings(t *testing.T, entry scancatalog.ScannerEntry, scanner *Scanner, command, projectDir string, reports []scannerReport) {
	completed := map[int]bool{0: true}
	for _, code := range entry.OkExitCodes {
		completed[code] = true
	}
	// Other scanners write progress to their error output, which says nothing.
	consoles := []string{"loading\n"}
	if entry.ErrorsOnStderr {
		consoles = []string{"", "a.lock: unreadable\n"}
	}
	type ending struct {
		code    int
		console string
	}
	var endings []ending
	for _, code := range []int{0, 1, 2, 127} {
		for _, console := range consoles {
			endings = append(endings, ending{code, console})
		}
	}
	for _, end := range endings {
		code := end.code
		for suffix, body := range map[string]string{".exit": strconv.Itoa(code) + "\n", ".errors": end.console} {
			if err := os.WriteFile(command+suffix, []byte(body), 0o600); err != nil {
				t.Error(err)
				return
			}
		}
		for _, report := range reports {
			if err := os.WriteFile(command+".report", []byte(report.body), 0o600); err != nil {
				t.Error(err)
				return
			}
			name := fmt.Sprintf("%s/%s, exit %d, %q on stderr, %s", entry.ID, entry.OutputParser, code, end.console, report.name)
			result, runErr := scanner.Run(context.Background(), scan.ScanRequest{ProjectDir: projectDir})
			finished := completed[code] && report.finished &&
				!(entry.ErrorsOnStderr && end.console != "") &&
				!(slices.Contains(entry.FindingsExitCodes, code) && report.findings == 0)
			if runErr != nil {
				if finished || report.findings > 0 {
					t.Errorf("%s: lost a usable report: %v", name, runErr)
				}
				continue
			}
			if result.FindingsCount != report.findings || len(result.Findings) != report.findings {
				t.Errorf("%s: %d findings, want %d", name, result.FindingsCount, report.findings)
			}
			coverage := scanoutput.CoverageForResult(result, string(sourcesnapshot.CaptureExact), string(sourcesnapshot.AdmissionScope))
			if coverage.IsEstablishesAbsence() != finished {
				t.Errorf("%s: coverage %s, finished %t", name, coverage, finished)
			}
			if coverage == api.ScanCoveragePartial && len(result.Warnings) == 0 {
				t.Errorf("%s: partial coverage without a stated gap", name)
			}
		}
	}
}
