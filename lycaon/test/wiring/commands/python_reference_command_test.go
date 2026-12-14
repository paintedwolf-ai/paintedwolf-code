package commands

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonMarkdownCommandReportsReferencePlace(t *testing.T) {
	run, ref := pythonRecordSession(t)
	run.seed(t, "guide.md", "# Marker "+ref+"\n")
	result := runRecordSteps(t, run, wiring.CitableStep{Command: "markdown-it guide.md"})[0]
	out, ok := probeOutcome(t, result)
	if !ok || out.Status != 0 || !strings.Contains(out.Stdout, "<h1>Marker "+ref+"</h1>") {
		t.Fatalf("markdown-it result present=%t status=%d", ok, out.Status)
	}
	recordPlaces(t, result, pythonruntime.ReferencePlace{Kind: "stdout", Count: 1})
}

func TestPythonUnsupportedMethodInStoredHTTPRecord(t *testing.T) {
	run, _ := pythonRecordSession(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(srv.Close)
	grantTransferPorts(t, run, srv.Listener)
	target := srv.URL + "/ordinary"
	runRecordSteps(t, run, pythonCall(fmt.Sprintf("import requests\nrequests.request('BREW',%q)", target)))
	lines := refusedRecordLines(t, "http.jsonl")
	if len(lines) != 1 || hits.Load() != 0 {
		t.Fatalf("HTTP records=%d receiver calls=%d", len(lines), hits.Load())
	}
	var row pythonevidence.LedgerHTTP
	testutil.FailErr(t, "decode stored request", json.Unmarshal(lines[0], &row))
	if row.Record.URL != target || row.Record.Method != "unknown" || row.Record.Status != 0 {
		t.Fatal("stored HTTP record lost the target, unsupported-method classification or pre-dispatch status")
	}
}

func TestPythonFinishedStreamReadsStayAtEOF(t *testing.T) {
	run, _ := pythonRecordSession(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, "ok")
	}))
	t.Cleanup(srv.Close)
	grantTransferPorts(t, run, srv.Listener)
	code := fmt.Sprintf(`import requests
url=%q
with requests.get(url, stream=True) as response:
    assert response.raw.read(4) == b'ok'
    assert response.raw.read1(1) == b''
    assert response.raw.read(4) == b''
assert response.raw.read1(1) == b''
assert requests.get(url).content == b'ok'
print('finished stream and next request')
`, srv.URL+"/stream")
	runRecordSteps(t, run, pythonCall(code))
	outProgram, out := lastPythonStage(t, run)
	if out.Stop != nil || out.ExitCode != 0 || !strings.Contains(outProgram.Stdout, "finished stream and next request") || hits.Load() != 2 {
		t.Fatalf("repeated EOF or subsequent request failed: status=%d stopped=%t requests=%d", out.ExitCode, out.Stop != nil, hits.Load())
	}
}

func TestPythonCommandReportsOnlyPublishedStreamReferences(t *testing.T) {
	run, ref := pythonRecordSession(t)
	run.seed(t, "test_pipe.py", "import os\ndef test_pipe():\n    print(os.environ['GRAFANA_PASS'])")
	out := runRecordSteps(t, run,
		wiring.CitableStep{Command: "pytest -s -q test_pipe.py | wc -l"},
		wiring.CitableStep{Command: "pytest -s -q test_pipe.py | cat"},
	)
	if strings.Contains(out[0].Content, ref) || !strings.Contains(out[1].Content, ref) {
		t.Fatal("pipe did not consume then publish the reference")
	}
	recordPlaces(t, out[0])
	recordPlaces(t, out[1], pythonruntime.ReferencePlace{Kind: "stdout", Count: 1})
}

func TestPythonPublishedFileLabelsRemainBoundedAndDistinct(t *testing.T) {
	run, _ := pythonRecordSession(t)
	prefix := strings.Repeat("a", 144)
	names := []string{prefix + "x", prefix + "y", "ghp_abcD01234efG56789hiJ01234klM56789noPQ", "ghp_defD01234efG56789hiJ01234klM56789noPQ"}
	code := "import os\nref=os.environ['GRAFANA_PASS']\n"
	for _, name := range names {
		code += fmt.Sprintf("with open(%q,'w') as f: f.write(ref)\n", name)
	}
	result := runRecordSteps(t, run, pythonCall(code))[0]
	for _, f := range result.Feedback {
		if f.Code != toolrejection.SecretReferenceNotResolvedCode {
			continue
		}
		data, err := json.Marshal(f.Details["secret_unresolved_places"])
		testutil.FailErr(t, "encode places", err)
		var places []pythonruntime.ReferencePlace
		testutil.FailErr(t, "read places", json.Unmarshal(data, &places))
		if len(places) != len(names) {
			t.Fatalf("wanted %d distinct published files, got %d", len(names), len(places))
		}
		for _, p := range places {
			if p.Kind != "file" || p.Count != 1 || p.Path == "" || len(p.Path) > 96 {
				t.Fatal("bad file label or count")
			}
		}
		return
	}
	t.Fatal("missing published-file advisory")
}

// The native shell owns this file publication. The Python stage returned its
// reference to that redirect, and the program delivered none in stdout.
func TestPythonShellRedirectIsOutsideGuestPublication(t *testing.T) {
	run, ref := pythonRecordSession(t)
	run.seed(t, "test_redirect.py", "import os\ndef test_redirect():\n    print(os.environ['GRAFANA_PASS'])")
	result := runRecordSteps(t, run, wiring.CitableStep{Command: "pytest -s -q test_redirect.py > out.txt"})[0]
	recordPlaces(t, result)
	if strings.Contains(result.Content, ref) {
		t.Fatal("redirected reference appeared in the tool result")
	}
	body := run.file(t, filepath.Join(run.dir, "out.txt"))
	if !strings.Contains(body, ref) || !strings.Contains(body, "1 passed") {
		t.Fatal("shell file omitted the reference or pytest completion")
	}
}
