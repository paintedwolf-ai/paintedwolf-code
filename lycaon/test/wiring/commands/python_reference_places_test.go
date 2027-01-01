package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"

	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func recordPlaces(t *testing.T, result *wire.ToolResult, want ...pythonruntime.ReferencePlace) {
	t.Helper()
	var observed []pythonruntime.ReferencePlace
	advisories := 0
	for _, feedback := range result.Feedback {
		if feedback.Code != policycode.SecretReferenceNotResolved.String() {
			continue
		}
		advisories++
		if _, ok := feedback.Details["secret_unresolved_places_display"]; ok {
			t.Fatal("stored interpolation text in structured feedback")
		}
		raw, err := json.Marshal(feedback.Details["secret_unresolved_places"])
		testutil.FailErr(t, "encode place records", err)
		var group []pythonruntime.ReferencePlace
		testutil.FailErr(t, "decode place records", json.Unmarshal(raw, &group))
		observed = append(observed, group...)
	}
	if !reflect.DeepEqual(observed, want) || (len(want) > 0 && advisories != 1) || (len(want) == 0 && advisories != 0) {
		t.Fatalf("expected %d places, observed %d in %d advisories", len(want), len(observed), advisories)
	}
}

func TestPythonFinishedRunReportsReferencePlaces(t *testing.T) {
	run, ref := pythonRecordSession(t)
	const prefix = "import os, sys\nv=os.environ['GRAFANA_PASS']\n"
	run.seed(t, "untouched.txt", ref)
	run.seed(t, "move-from.txt", ref)
	run.seed(t, "rewrite-from.txt", ref)
	run.seed(t, "test_reference.py", "def test_variable():\n    import os\n    print(os.environ['GRAFANA_PASS'])\n")
	results := runRecordSteps(t, run,
		recordScript(prefix+"print(v)"),
		recordScript(prefix+"open('config.ini','w').write('password='+v)"),
		recordScript(prefix+"open('first.ini','w').write(v*2)\nopen('second.ini','w').write(v)\nprint(v,file=sys.stderr)"),
		recordScript(prefix+"open('transient.txt','w').write(v)\nos.remove('transient.txt')"),
		recordScript(prefix+"print(v*10000)"),
		wiring.CitableStep{Command: "pytest -s -q test_reference.py"},
		recordScript(prefix+"os.rename('move-from.txt','move-to.txt')"),
		recordScript(prefix+"os.rename('rewrite-from.txt','rewrite-to.txt')\nopen('rewrite-to.txt','w').write(v*2)"),
		recordScript(prefix+`print(v)
for path in ['stdout', 'a" (3), "b', 'line\nbreak']:
    open(path,'w').write(v)
`),
	)
	for _, result := range results {
		if result.Outcome != wire.ToolResultOutcomeCompleted {
			t.Fatalf("tool %s outcome %s", result.Tool, result.Outcome)
		}
	}
	stdout := func(n int) pythonruntime.ReferencePlace {
		return pythonruntime.ReferencePlace{Kind: "stdout", Count: n}
	}
	file := func(path string, n int) pythonruntime.ReferencePlace {
		return pythonruntime.ReferencePlace{Kind: "file", Path: path, Count: n}
	}
	recordPlaces(t, results[0], stdout(1))
	if !strings.Contains(results[0].Content, ref) {
		t.Fatal("missing printed reference")
	}
	recordPlaces(t, results[1], file("config.ini", 1))
	if run.file(t, filepath.Join(run.dir, "config.ini")) != "password="+ref {
		t.Fatal("configuration changed")
	}
	recordPlaces(t, results[2], pythonruntime.ReferencePlace{Kind: "stderr", Count: 1}, file("first.ini", 2), file("second.ini", 1))
	recordPlaces(t, results[3])
	recordPlaces(t, results[4], stdout(10000))
	sess, err := run.h.Store.Sessions.Get(t.Context(), run.session)
	testutil.FailErr(t, "read session", err)
	limits, err := run.h.Sessions.Manager.Limits.Effective(t.Context(), sess)
	testutil.FailErr(t, "resolve session limits", err)
	_, body, _, ok := hostmarker.SplitToolJSONBody(results[4].Content)
	var printed portablepython.ToolResponse
	if !ok {
		t.Fatalf("no result body in %.200q", results[4].Content)
	}
	testutil.FailErr(t, "decode long output", json.Unmarshal([]byte(body), &printed))
	if size := len(printed.Stdout); !printed.StdoutTruncated || size == 0 || size > portablepython.DefaultInlineBudgetBytes {
		t.Fatalf("stdout of %d bytes, truncated %v, inline limit %d", size, printed.StdoutTruncated, portablepython.DefaultInlineBudgetBytes)
	}
	if size := len(results[4].Content); size > limits.MaxToolResultBytes {
		t.Fatalf("result of %d bytes exceeds the chat's limit %d", size, limits.MaxToolResultBytes)
	}
	recordPlaces(t, results[5], stdout(1))
	recordPlaces(t, results[6])
	recordPlaces(t, results[7], file("rewrite-to.txt", 2))
	if b, err := os.ReadFile(filepath.Join(run.dir, "move-to.txt")); err != nil || string(b) != ref {
		t.Fatal("untouched rename missing")
	}
	recordPlaces(t, results[8], stdout(1), file(`a" (3), "b`, 1), file("line\nbreak", 1), file("stdout", 1))
}

func TestPythonReferencePlacesSurviveCommandAndDirectStops(t *testing.T) {
	for _, entry := range []string{"python", "command"} {
		for _, stop := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stopped=%v", entry, stop), func(t *testing.T) {
				run, ref := pythonRecordSession(t)
				code := fmt.Sprintf(`import os,sys,requests
def test_places():
    try:
        open(%q)
    except PermissionError:
        pass
    else:
        raise AssertionError('unexpected mount')
    ref = os.environ['GRAFANA_PASS']
    print(ref,flush=True)
    print(ref,file=sys.stderr,flush=True)
    with open('places.txt','w') as f:
        f.write(ref)
    if open('run-mode.txt').read() == 'stop':
        requests.get('http://fixture.invalid/ordinary',data='plain')
if __name__ == '__main__':
    test_places()
`, "/"+uuid.NewString())
				run.seed(t, "test_places.py", code)
				arg := "ok"
				if stop {
					arg = "stop"
				}
				run.seed(t, "run-mode.txt", arg)
				step := recordScript(code)
				if entry == "command" {
					step = wiring.CitableStep{Command: "pytest -s -q test_places.py"}
				}
				result := runRecordSteps(t, run, step)[0]
				want := []pythonruntime.ReferencePlace{{Kind: "stdout", Count: 1}, {Kind: "stderr", Count: 1}}
				path := filepath.Join(run.dir, "places.txt")
				if stop {
					if _, err := os.Stat(path); !os.IsNotExist(err) {
						t.Fatal("the stopped guest published its staged file")
					}
				} else {
					if run.file(t, path) != ref {
						t.Fatal("the completed guest lost its published reference")
					}
					want = append(want, pythonruntime.ReferencePlace{Kind: "file", Path: "places.txt", Count: 1})
				}
				recordPlaces(t, result, want...)
				if outsideAttempts(t, result) < 1 {
					t.Fatal("missing denied operation")
				}
				for _, code := range []string{policycode.SecretReferenceNotResolved.String(), policycode.PythonPathOutsideFolders.String()} {
					if strings.Count(result.Content, hostmarker.CodeLine+" "+code) != 1 {
						t.Fatalf("expected one inline advisory for %s", code)
					}
				}
				if stop {
					found := false
					for _, f := range result.Feedback {
						found = found || f.Code == "TOOL_ARGS_INVALID"
					}
					if !found || !strings.Contains(result.Content, "GET requests cannot carry a body") || !strings.Contains(result.Content, "stdout (1), stderr (1)") {
						t.Fatal("the stopped result lost its native refusal or its rendered advisory")
					}
				} else if result.Outcome != wire.ToolResultOutcomeCompleted {
					t.Fatal("ordinary entry failed")
				}
			})
		}
	}
}

func TestPythonBareCommandHasNoGuestAdvisory(t *testing.T) {
	bin := t.TempDir()
	testutil.FailErr(t, "install shadow python3", os.WriteFile(filepath.Join(bin, "python3"), []byte("#!/bin/sh\nexit 72\n"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	python := os.Getenv("PW_TEST_HOST_PYTHON")
	if !filepath.IsAbs(python) {
		t.Fatal("test runner must supply the absolute host Python executable")
	}
	testutil.FailErr(t, "provide host python name", os.Symlink(python, filepath.Join(bin, "python")))
	run, ref := pythonRecordSession(t)
	run.seed(t, "places.py", fmt.Sprintf("print(%q)", ref))
	result := runRecordSteps(t, run, wiring.CitableStep{Command: "python places.py"})[0]
	out, ok := probeOutcome(t, result)
	if !ok || out.Status != 0 || strings.TrimSpace(out.Stdout) != ref {
		t.Fatalf("host interpreter result present=%t status=%d reference=%t", ok, out.Status, strings.TrimSpace(out.Stdout) == ref)
	}
	recordPlaces(t, result)
}

func TestPythonUnresolvedPlaceListBound(t *testing.T) {
	for _, n := range []int{16, 17} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			run, _ := pythonRecordSession(t)
			code := fmt.Sprintf("import os\nv=os.environ['GRAFANA_PASS']\nfor n in range(%d):\n with open('place-%%02d.txt'%%n,'w') as f: f.write(v)", n)
			result := runRecordSteps(t, run, recordScript(code))[0]
			var want []pythonruntime.ReferencePlace
			for i := 0; i < 16; i++ {
				want = append(want, pythonruntime.ReferencePlace{Kind: "file", Path: fmt.Sprintf("place-%02d.txt", i), Count: 1})
			}
			recordPlaces(t, result, want...)
			for _, f := range result.Feedback {
				if f.Code == policycode.SecretReferenceNotResolved.String() {
					if fmt.Sprint(f.Details["secret_unresolved_places_total"]) != strconv.Itoa(n) || fmt.Sprint(f.Details["secret_unresolved_places_omitted"]) != strconv.Itoa(n-16) {
						t.Fatal("feedback lost the true place count")
					}
				}
			}
			if strings.Contains(result.Content, "17 places total, 1 omitted") != (n == 17) || strings.Contains(result.Content, `"place-16.txt" (1)`) {
				t.Fatal("advisory did not describe its bounded place list")
			}
		})
	}
}

func TestPythonScratchAndCommandFilePlaces(t *testing.T) {
	run, _ := pythonRecordSession(t)
	run.seed(t, "test_places.py", "def test_places():\n import os,sys\n v=os.environ['GRAFANA_PASS']\n print(v,file=sys.stderr)\n with open('public.txt','w') as f: f.write(v)")
	results := runRecordSteps(t, run, recordScript("import os,tempfile\np=tempfile.gettempdir()+'/private.txt'\nwith open(p,'w') as f: f.write(os.environ['GRAFANA_PASS'])\nassert open(p).read()==os.environ['GRAFANA_PASS']\nprint('scratch-witness')"), wiring.CitableStep{Command: "pytest -s -q test_places.py"})
	if !strings.Contains(results[0].Content, "scratch-witness") || results[0].Outcome != wire.ToolResultOutcomeCompleted || results[1].Outcome != wire.ToolResultOutcomeCompleted {
		t.Fatal("workspace or scratch fixture failed")
	}
	recordPlaces(t, results[0])
	recordPlaces(t, results[1], pythonruntime.ReferencePlace{Kind: "stderr", Count: 1}, pythonruntime.ReferencePlace{Kind: "file", Path: "public.txt", Count: 1})
}

func TestPythonScreensManagedTextAndException(t *testing.T) {
	run, _ := pythonRecordSession(t)
	// The synthetic fixture has no credential authority. Type it into code so every durable
	// observation is exercised without resolving a capability into the guest environment.
	code := fmt.Sprintf("import sys\nv=%q\nprint('out-'+v,flush=True)\nprint('err-'+v,file=sys.stderr,flush=True)\nraise RuntimeError('raised-'+v)", sinkSentinel)
	runRecordSteps(t, run, recordScript(code))
	out := lastPythonResponse(t, run)
	if out.ExitCode == 0 || !strings.Contains(out.Stdout, "out-") || !strings.Contains(out.Stderr, "err-") || !strings.Contains(out.Stderr, "raised-") {
		t.Fatal("guest exception or its output witness is missing")
	}
	assertScreenedRecordFiles(t)
}

func TestPythonScreensManagedTextInHostStop(t *testing.T) {
	run, _ := pythonRecordSession(t)
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer server.Close()
	grantTransferPorts(t, run, server.Listener)
	// Use a public fixture and a request rejected by the native validator before transport.
	code := fmt.Sprintf("import requests\nv=%q\nrequests.get(%q+v,data='plain')", sinkSentinel, server.URL+"/catalog/")
	runRecordSteps(t, run, recordScript(code))
	out := lastPythonResponse(t, run)
	if hits.Load() != 0 || out.Stop == nil || out.Stop.Code != policycode.ToolArgsInvalid {
		t.Fatal("expected a host validation stop before transport")
	}
	dest, cause, found := strings.Cut(out.Stop.Reason, ": ")
	if !found || !strings.HasPrefix(dest, server.URL+"/catalog/") || strings.Contains(dest, sinkSentinel) ||
		cause != "GET requests cannot carry a body; set an explicit body-capable method" {
		t.Fatal("host stop lost its screened destination or native validation reason")
	}
	var stored bool
	for _, line := range refusedRecordLines(t, "executions.jsonl") {
		var record pythonevidence.ExecutionRecord
		testutil.FailErr(t, "decode stored host refusal", json.Unmarshal(line, &record))
		if record.ExecutionID == out.ExecutionID && record.Stop != nil && record.Stop.Code == out.Stop.Code && record.Stop.Reason == out.Stop.Reason {
			stored = true
		}
	}
	if !stored {
		t.Fatal("stored host stop differs from returned refusal")
	}
	assertScreenedRecordFiles(t)
}

func assertScreenedRecordFiles(t *testing.T) {
	t.Helper()
	dir := filepath.Join(os.Getenv("LYCAON_CONFIG_DIR"), "portable-python", "receipts")
	entries, err := os.ReadDir(dir)
	testutil.FailErr(t, "list stored records", err)
	if len(entries) == 0 {
		t.Fatal("no stored records")
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		testutil.FailErr(t, "read stored record", err)
		for _, f := range append([]string{sinkSentinel}, secretmatch.EncodedForms(sinkSentinel)...) {
			if bytes.Contains(b, []byte(f)) {
				t.Fatal("stored record retained synthetic managed bytes")
			}
		}
	}
}

func TestPythonScreenedNamedFileAndUnknownDestination(t *testing.T) {
	run, _ := pythonRecordSession(t)
	// A deliberately invalid, generated token shape exercises the filename screen.
	const name = "ghp_" + "abcD01234efG56789hiJ01234klM56789noPQ"
	write := fmt.Sprintf("import os\nwith open(%q,'w') as f: f.write(os.environ['GRAFANA_PASS'])", name)
	invalid := `import requests
r=requests.Request('GET','http://fixture.invalid/path').prepare()
r.url='http://fixture.invalid/100%'
requests.Session().send(r)`
	results := runRecordSteps(t, run, recordScript(write), recordScript(invalid))
	var filePlace bool
	for _, f := range results[0].Feedback {
		if f.Code != policycode.SecretReferenceNotResolved.String() {
			continue
		}
		raw, err := json.Marshal(f.Details["secret_unresolved_places"])
		testutil.FailErr(t, "encode file facts", err)
		var places []pythonruntime.ReferencePlace
		testutil.FailErr(t, "decode file facts", json.Unmarshal(raw, &places))
		if len(places) == 1 && places[0].Kind == "file" && places[0].Count == 1 && places[0].Path != "" && !strings.Contains(places[0].Path, name) {
			filePlace = strings.Contains(results[0].Content, strconv.Quote(places[0].Path))
		}
	}
	if !filePlace || strings.Contains(results[0].Content, name) {
		t.Fatal("file place was not screened and quoted")
	}
	resp := lastPythonResponse(t, run)
	if resp.Stop == nil || resp.Stop.Reason != "HTTP destination unknown: invalid prepared request URL" {
		t.Fatal("unparseable destination did not produce the fixed host refusal")
	}
}
