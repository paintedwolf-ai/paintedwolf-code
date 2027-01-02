package guidance

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func textDigest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// printed is a numbered reading of lines start to end of a file with this content.
func printed(handle, path, content string, start, end int) evidence.Record {
	body := make([]string, 0, end-start+1)
	for range end - start + 1 {
		body = append(body, "a line of the file")
	}
	return evidence.Record{
		Handle: handle, Kind: "read", Shape: evidence.ShapeFileRegion, SourceTool: "command", Path: path,
		Body: body, LineRanges: []evidence.LineRange{{Start: start, End: end}},
		SourceDelivery: &evidence.SourceDelivery{
			ResponseID: "r", DeliveryID: handle, StartLine: start, EndLine: end, LineNumbered: true,
			Source: toolcontract.SourcePin{Representation: toolcontract.UTF8SourceBytes, SHA256: textDigest(content)},
		},
	}
}

func pageOf(handle, path string) evidence.Record {
	return evidence.Record{Handle: handle, Kind: "page", Shape: evidence.ShapeSurfaceSnapshot, Surface: evidence.SurfaceDOM, SourceTool: "page_close", Path: path}
}

// Only an observation that showed text of the cited file may be offered for its lines.
func TestRepairOffersOnlyWhatShowedTheFile(t *testing.T) {
	t.Parallel()
	page := pageOf("page#6", "index.html")
	shown := printed("read#1", "index.html", "v1", 1, 9)
	for name, tc := range map[string]struct {
		citation citationmd.Citation
		records  []evidence.Record
		want     any
	}{
		"only a page was served from it":      {citationmd.Citation{Path: "index.html", Line: 4}, []evidence.Record{page}, nil},
		"the citation names the page":         {citationmd.Citation{Handle: "page#6", Path: "index.html", Line: 4}, []evidence.Record{page}, nil},
		"a reading showed the line":           {citationmd.Citation{Handle: "page#6", Path: "index.html", Line: 4}, []evidence.Record{shown, page}, "index.html:4"},
		"a reading showed only other lines":   {citationmd.Citation{Path: "index.html", Line: 40}, []evidence.Record{shown, page}, "read#1"},
		"the page itself, with a line number": {citationmd.Citation{Handle: "page#6", Line: 4}, []evidence.Record{page}, "page#6"},
	} {
		got := citationRepairOffer(evidence.CitationRoots{}, evidence.AssembleLedger(tc.records), tc.citation)
		if got["use"] != tc.want {
			t.Errorf("%s: offer = %v, want %v", name, got, tc.want)
		}
	}
}

func TestACoordinateSettlesOnAnotherReadingOfTheSameContent(t *testing.T) {
	t.Parallel()
	first := printed("read#11", "index.html", "v1", 1, 80)
	stale := printed("read#12", "index.html", "v0", 120, 200)
	stale.SupersededBy = "edit#1"
	unpinned := printed("read#12", "index.html", "v1", 120, 200)
	unpinned.SourceDelivery.Source.SHA256 = ""
	for name, tc := range map[string]struct {
		records []evidence.Record
		cited   WorkerFindingInput
		handle  string
	}{
		"another reading shows the line":      {[]evidence.Record{first, printed("read#12", "index.html", "v1", 120, 200)}, WorkerFindingInput{Evidence: "read#11", Path: "index.html", Line: 182}, "read#12"},
		"the readings cover a range together": {[]evidence.Record{first, printed("read#12", "index.html", "v1", 81, 99)}, WorkerFindingInput{Evidence: "read#11", Path: "index.html", Line: 78, EndLine: 84}, "read#11"},
		"no reading shows the line":           {[]evidence.Record{first, printed("read#12", "index.html", "v1", 120, 150)}, WorkerFindingInput{Evidence: "read#11", Path: "index.html", Line: 182}, ""},
		"the other reading has other content": {[]evidence.Record{first, printed("read#12", "index.html", "v2", 120, 200)}, WorkerFindingInput{Evidence: "read#11", Path: "index.html", Line: 182}, ""},
		"the other reading is superseded":     {[]evidence.Record{first, stale}, WorkerFindingInput{Evidence: "read#11", Path: "index.html", Line: 182}, ""},
		"the content is unknown":              {[]evidence.Record{first, unpinned}, WorkerFindingInput{Evidence: "read#11", Path: "index.html", Line: 182}, ""},
		"the handle names another file":       {[]evidence.Record{printed("read#11", "other.html", "v1", 1, 80), printed("read#12", "index.html", "v1", 120, 200)}, WorkerFindingInput{Evidence: "read#11", Path: "index.html", Line: 182}, ""},
		"the handle names a page":             {[]evidence.Record{pageOf("page#6", "index.html"), printed("read#12", "index.html", "v1", 120, 200)}, WorkerFindingInput{Evidence: "page#6", Path: "index.html", Line: 182}, ""},
		"another worker read it":              {[]evidence.Record{first, printed("leg:read#12", "index.html", "v1", 120, 200)}, WorkerFindingInput{Evidence: "read#11", Path: "index.html", Line: 182}, ""},
	} {
		res := resolveWorkerFindingCitation(evidence.CitationRoots{}, tc.cited, evidence.AssembleLedger(tc.records))
		if res.Verdict.Grounded() != (tc.handle != "") || tc.handle != "" && (res.Handle != tc.handle || res.Line != tc.cited.Line || res.EndLine != tc.cited.EndLine) {
			t.Errorf("%s: %+v, want handle %q", name, res, tc.handle)
		}
	}
}

func TestLinesOfAnOwnWriteCountWhileTheFileHoldsThem(t *testing.T) {
	t.Parallel()
	const wrote = "<html>\n<body>the written body</body>\n</html>\n"
	dir := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600))
	}
	write("index.html", wrote)
	write("changed.html", wrote+"<!-- by somebody else -->\n")
	write("fetched.html", wrote)
	write("unwritten.html", wrote)
	root := projectroot.RootRef{ID: "app", Label: "app", Path: dir, IsPrimary: true}
	roots := evidence.CitationRoots{ActiveRootID: "app", ProjectDir: dir, Roots: []projectroot.RootRef{root}}
	fetched := evidence.BuildEvidenceRecord(roots, "http_request",
		map[string]any{"url": "https://api.external.example/fetched.html", "response_path": "fetched.html"},
		evidence.ToolOutput{Body: `{"status":200,"url":"https://api.external.example/fetched.html","response_path":"fetched.html"}`})
	fetched.Handle = "http_request#1"
	ev := evidence.AssembleLedger([]evidence.Record{
		{Handle: "command#1", Kind: "command", Shape: evidence.ShapeCommand, SourceTool: "command"},
		fetched, pageOf("page#6", "index.html"),
		printed("read#1", "index.html", wrote, 1, 1), printed("read#2", "index.html", "older", 1, 1), printed("read#3", "other.html", wrote, 1, 1),
	})
	digest := []string{textDigest(wrote)}
	ev.SetOwnWrites(map[string][]string{"index.html": digest, "changed.html": digest, "fetched.html": digest, "gone.html": digest}, projectroot.SessionAreas{})

	settles := func(roots evidence.CitationRoots, ev evidence.Ledger, cited WorkerFindingInput) bool {
		return resolveWorkerFindingCitation(roots, cited, ev).Verdict.Grounded()
	}
	for name, tc := range map[string]struct {
		cited WorkerFindingInput
		want  bool
	}{
		"a line":                           {WorkerFindingInput{Path: "index.html", Line: 2}, true},
		"a range":                          {WorkerFindingInput{Path: "index.html", Line: 1, EndLine: 3}, true},
		"its text":                         {WorkerFindingInput{Path: "index.html", Line: 2, Excerpt: "the written body"}, true},
		"the command that wrote it":        {WorkerFindingInput{Evidence: "command#1", Path: "index.html", Line: 2}, true},
		"a reading of this content":        {WorkerFindingInput{Evidence: "read#1", Path: "index.html", Line: 2}, true},
		"a reading of older content":       {WorkerFindingInput{Evidence: "read#2", Path: "index.html", Line: 2}, false},
		"a reading of another file":        {WorkerFindingInput{Evidence: "read#3", Path: "index.html", Line: 2}, false},
		"a page served from it":            {WorkerFindingInput{Evidence: "page#6", Path: "index.html", Line: 2}, false},
		"text that is not there":           {WorkerFindingInput{Path: "index.html", Line: 2, Excerpt: "some other body"}, false},
		"a line past the end":              {WorkerFindingInput{Path: "index.html", Line: 4}, false},
		"a range past the end":             {WorkerFindingInput{Path: "index.html", Line: 2, EndLine: 4}, false},
		"a file changed since":             {WorkerFindingInput{Path: "changed.html", Line: 2}, false},
		"a file with an external origin":   {WorkerFindingInput{Path: "fetched.html", Line: 2}, false},
		"a file that is gone":              {WorkerFindingInput{Path: "gone.html", Line: 1}, false},
		"a file the session did not write": {WorkerFindingInput{Path: "unwritten.html", Line: 2}, false},
	} {
		if got := settles(roots, ev, tc.cited); got != tc.want {
			t.Errorf("%s: settles = %v, want %v", name, got, tc.want)
		}
	}

	cited := WorkerFindingInput{Path: "index.html", Line: 2}
	var parent evidence.Ledger
	evidence.MergeLedger(&parent, evidence.NamespaceLedger(ev, "leg"))
	if settles(roots, parent, cited) {
		t.Error("a worker's own write settled its parent's citation")
	}
	evidence.MergeLedger(&parent, ev)
	if !settles(roots, parent, cited) {
		t.Error("the session's own write was lost beside its workers' evidence")
	}

	// A worker's files are in its copy; the project's folder holds something else.
	copied := roots
	copied.Checkout = roots.Roots
	trunk := root
	trunk.Path = t.TempDir()
	copied.Roots = []projectroot.RootRef{trunk}
	if !settles(copied, ev, cited) {
		t.Error("a worker's write in its own copy did not count")
	}
	copied.Checkout = nil
	if settles(copied, ev, cited) {
		t.Error("a write counted where the file is not")
	}

	if got := citationRepairOffer(roots, ev, citationmd.Citation{Handle: "page#6", Path: "index.html", Line: 2}); got["use"] != "index.html:2" {
		t.Errorf("offer for a page of an own file = %v", got)
	}
}
