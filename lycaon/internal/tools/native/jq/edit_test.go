package jq

import (
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/docedit"
)

func runEdit(t *testing.T, path, text, query string) (string, error) {
	t.Helper()
	return editDocument(t, editRequest{path: path, query: query, text: text}, nil)
}

type editRequest struct {
	path, format, query, text string
	variables                 []Variable
}

func editDocument(t *testing.T, req editRequest, quote docedit.Quoter) (string, error) {
	t.Helper()
	doc, err := OpenDocument(req.path, req.format, req.text)
	if err != nil {
		return "", err
	}
	doc.doc.Quote = quote
	program, err := CompileProgram(req.query, ProgramOptions{Variables: req.variables})
	testutil.FailErr(t, "compile "+req.query, err)
	inputs, err := doc.Inputs()
	if err != nil {
		return "", err
	}
	var outputs []Output
	for i, input := range inputs {
		_, err := program.Run(t.Context(), input, func(v any) error {
			outputs = append(outputs, Output{Value: v, Input: i})
			return nil
		})
		if err != nil {
			return "", err
		}
	}
	return doc.Apply(req.query, inputs, outputs)
}

func mustEdit(t *testing.T, path, text, query string) string {
	t.Helper()
	got, err := runEdit(t, path, text, query)
	testutil.FailErr(t, "edit "+path, err)
	return got
}

func wantReject(t *testing.T, err error, code string) *toolrejection.ToolReject {
	t.Helper()
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code.String() != code {
		t.Fatalf("err = %v, want %s", err, code)
	}
	gc := oar.NewGuardContext()
	gc.ObservationData = reject.Data
	if _, err := oar.ProjectActivation(gc); err != nil {
		t.Fatalf("diagnostic projection for %v: %v", reject.Code, err)
	}
	return reject
}

func TestEditJSONPreservesLiteralsOrderAndLayout(t *testing.T) {
	src := "{\n\t\"zeta\": 12345678901234567890,\n\t\"alpha\": 1.10,\n\t\"url\": \"a<b>&c\",\n\t\"count\": 1\n}\n"
	got := mustEdit(t, "config.json", src, ".count = 2")
	want := "{\n\t\"zeta\": 12345678901234567890,\n\t\"alpha\": 1.10,\n\t\"url\": \"a<b>&c\",\n\t\"count\": 2\n}\n"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestEditJSONNewKeysFollowSourceKeys(t *testing.T) {
	got := mustEdit(t, "a.json", `{"b":1,"a":2}`, `.c = 3 | .aa = 4`)
	if got != `{"b":1,"a":2,"c":3,"aa":4}` {
		t.Fatalf("got %s", got)
	}
}

func TestEditYAMLKeepsCommentsAndUnchangedLiterals(t *testing.T) {
	src := "# service settings\nname: api # the service\nversion: 1.0\nport: 8080\nlabels:\n  - web\n  - edge # public\n"
	got := mustEdit(t, "svc.yaml", src, `.port = 9090 | .labels += ["new"]`)
	for _, want := range []string{"# service settings", "# the service", "version: 1.0", "port: 9090", "- edge # public", "- new"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
}

func TestEditYAMLChangedScalarKeepsItsComment(t *testing.T) {
	got := mustEdit(t, "a.yaml", "replicas: 2 # scaled by ops\n", ".replicas = 3")
	if got != "replicas: 3 # scaled by ops\n" {
		t.Fatalf("got %q", got)
	}
}

func TestEditYAMLStreamMapsResultsToTheirDocuments(t *testing.T) {
	src := "kind: Service # svc\nname: a\n---\nkind: Deployment\nname: b\n"
	got := mustEdit(t, "k8s.yaml", src, `select(.kind == "Service") | .name = "c"`)
	if !strings.Contains(got, "kind: Service # svc") || !strings.Contains(got, "name: c") || strings.Contains(got, "Deployment") {
		t.Fatalf("got:\n%s", got)
	}
}

func TestEditTOMLPreservesNumberTypesOrderAndInlineTables(t *testing.T) {
	src := "[package]\nname = \"demo\"\nversion = \"0.1.0\"\nedition = 2021\nratio = 1.0\n\n[dependencies]\nserde = { version = \"1\", features = [\"derive\"] }\n"
	got := mustEdit(t, "Cargo.toml", src, `.package.version = "0.2.0"`)
	want := "[package]\nname = \"demo\"\nversion = \"0.2.0\"\nedition = 2021\nratio = 1.0\n\n[dependencies]\nserde = { version = \"1\", features = [\"derive\"] }\n"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestEditTOMLArrayTablesStaySections(t *testing.T) {
	src := "[[bin]]\nname = \"a\"\n\n[[bin]]\nname = \"b\"\n"
	got := mustEdit(t, "Cargo.toml", src, `.bin += [{"name": "c"}]`)
	if strings.Count(got, "[[bin]]") != 3 || !strings.Contains(got, "name = \"c\"") {
		t.Fatalf("got:\n%s", got)
	}
}

func TestEditYAMLKeepsATag(t *testing.T) {
	for query, want := range map[string]string{".n = 2": "ref: !Ref bucket\nn: 2\n", `.ref = "other"`: "ref: !Ref other\nn: 1\n"} {
		if got := mustEdit(t, "t.yaml", "ref: !Ref bucket\nn: 1\n", query); got != want {
			t.Errorf("%s gave %q, want %q", query, got, want)
		}
	}
}

func TestEditTOMLKeepsCommentsAndRefusesNull(t *testing.T) {
	got := mustEdit(t, "Cargo.toml", "[package]\n# pinned\nname = \"demo\"\n", `.package.name = "x"`)
	if want := "[package]\n# pinned\nname = \"x\"\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	_, err := runEdit(t, "Cargo.toml", "[package]\nname = \"demo\"\n", `.package.name = null`)
	wantReject(t, err, "JQ_EDIT_ENCODE")
}

func TestEditJSONLinesFiltersRecords(t *testing.T) {
	src := "{\"id\":1,\"keep\":true}\n{\"id\":2,\"keep\":false}\n{\"id\":3,\"keep\":true}\n"
	got := mustEdit(t, "events.jsonl", src, "select(.keep)")
	if got != "{\"id\":1,\"keep\":true}\n{\"id\":3,\"keep\":true}\n" {
		t.Fatalf("got %q", got)
	}
}

func TestEditRefusesEmptyAndFannedOutResults(t *testing.T) {
	_, err := runEdit(t, "a.json", `{"a":1}`, "empty")
	wantReject(t, err, "JQ_EDIT_EMPTY")
	_, err = runEdit(t, "a.json", `{"a":[1,2]}`, ".a[]")
	wantReject(t, err, "JQ_EDIT_RESULT_COUNT")
}

// An alias shows what its anchor holds. It stays when the program changes both
// alike, and gives way to a value of its own when the program does not.
func TestEditYAMLFollowsAnchorsAndMerges(t *testing.T) {
	const src = "base: &base\n  image: api\n  n: 1.0\nweb: *base # shared\njob:\n  <<: *base\n  n: 2.0\nport: 1\nref: !Ref bucket\n"
	for _, tc := range []struct{ query, from, to string }{
		{".port = 2", "port: 1", "port: 2"},
		{`.ref = "other"`, "bucket", "other"},
		{`del(.base.image, .web.image, .job.image)`, "  image: api\n", ""},
		{`del(.base.image, .web.image)`, "  image: api\n  n: 1.0\nweb: *base # shared\njob:\n  <<: *base\n  n: 2.0\n", "  n: 1.0\nweb: *base # shared\njob:\n  <<: *base\n  n: 2.0\n  image: api\n"},
		{`(.base, .web, .job).image = "x"`, "api", "x"},
		{`.job.image = "x"`, "  n: 2.0\n", "  n: 2.0\n  image: x\n"},
		{`(.base, .job).image = "x"`, "api\n  n: 1.0\nweb: *base # shared\n", "x\n  n: 1.0\nweb: # shared\n  image: api\n  n: 1.0\n"},
	} {
		if got, want := mustEdit(t, "compose.yaml", src, tc.query), strings.Replace(src, tc.from, tc.to, 1); got != want {
			t.Errorf("%s gave %q, want %q", tc.query, got, want)
		}
	}
	const twice = "a: &x 1.0\nb: *x\nc: &x 2.0\nd: *x\n"
	if got, want := mustEdit(t, "twice.yaml", twice, "(.a, .b) = 3"), strings.Replace(twice, "1.0", "3", 1); got != want {
		t.Errorf("an anchor stated twice gave %q, want %q", got, want)
	}
	_, err := runEdit(t, "compose.yaml", src, `del(.base)`)
	reject := wantReject(t, err, "JQ_EDIT_LOSSY")
	if reject.Data["line"] == nil {
		t.Fatalf("the refusal names no place: %v", reject.Data)
	}
}

func TestFormatRecoveryRoutesEveryDecoder(t *testing.T) {
	_, err := DetectFormat("", "unsupported")
	reject := wantReject(t, err, "JQ_FORMAT_INVALID")
	choices := strings.Split(reject.Data["allowed"].(string), ", ")
	if len(choices) != len(documentFormats) {
		t.Fatalf("allowed formats %v do not cover decoders", choices)
	}
	for i, name := range choices {
		format, err := DetectFormat("", strings.ToUpper(name))
		if err != nil || format != name {
			t.Fatalf("cannot select advertised format %q: %q, %v", name, format, err)
		}
		if i > 0 && documentFormats[choices[i-1]].priority >= documentFormats[name].priority {
			t.Fatalf("ambiguous detection order %v", choices)
		}
		for _, ext := range documentFormats[name].extensions {
			if detected, err := DetectFormat("input"+ext, ""); err != nil || detected != name {
				t.Fatalf("extension %q routes to %q, want %q: %v", ext, detected, name, err)
			}
		}
	}
}

func TestEditFormatSelectionPreservesSourceSemantics(t *testing.T) {
	for _, tc := range []struct{ input, format, ext string }{
		{`{"n":1}`, "json", ".json"},
		{"n: 1\n", "yaml", ".yaml"},
		{"[record]\nn = 1\n", "toml", ".toml"},
	} {
		for _, req := range []editRequest{
			{path: "input"},
			{path: "input" + strings.ToUpper(tc.ext)},
			{path: "input.json", format: strings.ToUpper(tc.format)},
		} {
			req.text = tc.input
			req.query = "walk(if type == \"number\" then . + 1 else . end)"
			got, err := editDocument(t, req, nil)
			testutil.FailErr(t, "edit "+tc.format, err)
			if want := strings.Replace(tc.input, "1", "2", 1); got != want {
				t.Fatalf("%+v yielded %q", req, got)
			}
		}
	}
}

func TestEditRefusesPartialOutputAndUnsafeFallback(t *testing.T) {
	deep := strings.Repeat("[", docedit.MaxDepth+1) + "0" + strings.Repeat("]", docedit.MaxDepth+1)
	for _, tc := range []struct{ path, text, query, code string }{
		{"input", deep, ".", "JQ_DOCUMENT_DEPTH"},
		{"input", "a: 1\na: 2\n", ".", "JQ_EDIT_LOSSY"},
		{"input.json", "n: 1\n", ".", "JQ_PARSE"},
		{"input", "[", ".", "JQ_PARSE"},
	} {
		got, err := runEdit(t, tc.path, tc.text, tc.query)
		wantReject(t, err, tc.code)
		if got != "" {
			t.Fatalf("%s returned partial output %q", tc.code, got)
		}
	}
}

// A guarded assignment changes the one string it names, or reports no match;
// the check made before the new value is known agrees with the assignment.
func TestScalarAssignmentAgreesWithItsCheck(t *testing.T) {
	const src = "{\n  \"token\": \"old\",\n  \"count\": 1.10,\n  \"hosts\": [{\"name\": \"a\"}, \"b\"]\n}\n"
	key := func(name string) ScalarPathStep { return ScalarPathStep{Key: name} }
	index := func(i int) ScalarPathStep { return ScalarPathStep{Index: i, IsIndex: true} }
	old, other := "old", "other"
	doc, err := OpenDocument("cfg.json", "", src)
	testutil.FailErr(t, "open document", err)
	for name, tc := range map[string]struct {
		path    []ScalarPathStep
		old     *string
		matched bool
		fails   bool
	}{
		"plain field":           {path: []ScalarPathStep{key("token")}, matched: true},
		"guarded field":         {path: []ScalarPathStep{key("token")}, old: &old, matched: true},
		"new field":             {path: []ScalarPathStep{key("added")}, matched: true},
		"list item":             {path: []ScalarPathStep{key("hosts"), index(1)}, matched: true},
		"field in a list item":  {path: []ScalarPathStep{key("hosts"), index(0), key("name")}, matched: true},
		"no path":               {fails: true},
		"object as text":        {path: []ScalarPathStep{key("hosts")}, fails: true},
		"list item object":      {path: []ScalarPathStep{key("hosts"), index(0)}, fails: true},
		"item out of range":     {path: []ScalarPathStep{key("hosts"), index(2)}, fails: true},
		"index into text":       {path: []ScalarPathStep{key("token"), index(0)}, fails: true},
		"field of text":         {path: []ScalarPathStep{key("token"), key("x")}, fails: true},
		"missing parent":        {path: []ScalarPathStep{key("none"), key("x")}, fails: true},
		"guard on missing":      {path: []ScalarPathStep{key("none")}, old: &old},
		"guard on number":       {path: []ScalarPathStep{key("count")}, old: &old},
		"guard under missing":   {path: []ScalarPathStep{key("none"), key("x")}, old: &old},
		"guard out of range":    {path: []ScalarPathStep{key("hosts"), index(2)}, old: &old},
		"guard on object":       {path: []ScalarPathStep{key("hosts"), index(0)}, old: &old},
		"guard index into text": {path: []ScalarPathStep{key("token"), index(0)}, old: &old},
		"guard field of text":   {path: []ScalarPathStep{key("token"), key("x")}, old: &old},
	} {
		checked, checkErr := doc.ValidateScalarTarget(tc.path, tc.old != nil)
		text, matched, err := doc.AssignScalar(tc.path, "new", tc.old, nil)
		if (checkErr != nil) != tc.fails || (err != nil) != tc.fails || checked != tc.matched || matched != tc.matched {
			t.Errorf("%s: check=%t (%v) assign=%t (%v), want matched=%t fails=%t", name, checked, checkErr, matched, err, tc.matched, tc.fails)
		}
		if matched && (!strings.Contains(text, "\"new\"") || !strings.Contains(text, "1.10")) {
			t.Errorf("%s: edited text = %q", name, text)
		}
	}
	if text, matched, err := doc.AssignScalar([]ScalarPathStep{key("token")}, "new", &other, nil); err != nil || matched || text != "" {
		t.Errorf("a different old value matched: %q %t %v", text, matched, err)
	}
	if got, _ := doc.Values()[0].Member("token"); got.Text != "old" {
		t.Errorf("an assignment changed the open document: %v", got)
	}

	stream, err := OpenDocument("log.jsonl", "", "{\"a\":1}\n{\"a\":2}\n")
	testutil.FailErr(t, "open stream", err)
	_, checkErr := stream.ValidateScalarTarget([]ScalarPathStep{key("a")}, false)
	wantReject(t, checkErr, "JQ_EDIT_RESULT_COUNT")
	_, _, err = stream.AssignScalar([]ScalarPathStep{key("a")}, "new", nil, nil)
	wantReject(t, err, "JQ_EDIT_RESULT_COUNT")
}

// Members that a table gets as its first own lines stand below one header.
func TestEditTOMLOpensAnImpliedTableOnce(t *testing.T) {
	for _, tc := range []struct{ src, query, want string }{
		{"[a.sub]\nz = 3\n", ".a.x = 1 | .a.y = 2 | .a.w = 4", "[a]\nx = 1\ny = 2\nw = 4\n\n[a.sub]\nz = 3\n"},
		{"[a.b.c]\nz = 3\n", ".a.x = 1 | .a.y = 2 | .a.b.x = 1 | .a.b.y = 2", ""},
		{"[a]\nz = 3\n", ".x = 1 | .y = 2", "x = 1\ny = 2\n\n[a]\nz = 3\n"},
	} {
		got := mustEdit(t, "a.toml", tc.src, tc.query)
		if tc.want != "" && got != tc.want || !strings.HasSuffix(got, tc.src) {
			t.Errorf("%s gave:\n%s\nwant:\n%s", tc.query, got, tc.want)
		}
	}
}

// A line added after a new table still goes to the table it was added to.
func TestEditTOMLKeepsLinesAboveNewTables(t *testing.T) {
	for _, tc := range []struct{ src, query, want string }{
		{"a = 1\n", ".t = {x: 1} | .b = 2", "a = 1\nb = 2\n\n[t]\nx = 1\n"},
		{"[a]\nz = 1\n", ".a.t = {x: 1} | .a.y = 2", "[a]\nz = 1\ny = 2\n\n[a.t]\nx = 1\n"},
		{"[p]\nz = 1\n[a.sub]\nz = 1\n", ".a.x = 1 | .p.y = 2", "[p]\nz = 1\ny = 2\n[a]\nx = 1\n\n[a.sub]\nz = 1\n"},
	} {
		if got := mustEdit(t, "a.toml", tc.src, tc.query); got != tc.want {
			t.Errorf("%s gave:\n%s\nwant:\n%s", tc.query, got, tc.want)
		}
	}
}

// Whatever format a file has, a text that has to be found in it again is
// written in a spelling its readers know, also as a part of a longer text; a
// key cannot be. A new format needs a sample here.
func TestEveryFormatSpellsRecognizableTexts(t *testing.T) {
	const secret = "first line\nsecond\x1b\x7f\u0085 line"
	quote := func(text string) (string, error) {
		if !strings.Contains(text, secret) {
			return "", nil
		}
		quoted, ok := secretmatch.QuotedLine(text)
		if !ok {
			return "", errors.New("not valid text")
		}
		return quoted, nil
	}
	samples := map[string]string{"json": "{\"a\": \"x\"}\n", "yaml": "a: |-\n  x\n  y\n", "toml": "a = \"x\"\n"}
	for format := range documentFormats {
		if format == "auto" {
			continue
		}
		src, ok := samples[format]
		if !ok {
			t.Errorf("no sample of a %s file", format)
			continue
		}
		request := editRequest{path: "a", format: format, text: src, variables: []Variable{{Name: "v", Value: secret}}}
		request.query = `.a = "Bearer \($v)!" | .list = [$v] | .table = {deep: $v} | .other = "p\nq"`
		got, err := editDocument(t, request, quote)
		testutil.FailErr(t, "edit "+format, err)
		again, err := openAs(format, got)
		testutil.FailErr(t, "reopen "+format, err)
		if held, _ := again.Values()[0].Member("a"); held == nil || held.Text != "Bearer "+secret+"!" {
			t.Errorf("%s holds another text: %q", format, got)
		}
		hidden := got
		for _, form := range secretmatch.EncodedForms(secret) {
			hidden = strings.ReplaceAll(hidden, form, "")
		}
		if strings.Contains(hidden, "first line") || strings.Contains(hidden, "second") {
			t.Errorf("%s states the text in an unknown spelling: %q", format, got)
		}
		request.query = `.[$v] = 1`
		_, err = editDocument(t, request, quote)
		wantReject(t, err, "JQ_EDIT_LOSSY")
		// Text that is not UTF-8 has no such spelling.
		request.Query, request.Variables = `.added = $v`, []Variable{{Name: "v", Value: secret + "\xff"}}
		_, err = Edit(t.Context(), request, quote)
		wantReject(t, err, "JQ_EDIT_ENCODE")
	}
}
