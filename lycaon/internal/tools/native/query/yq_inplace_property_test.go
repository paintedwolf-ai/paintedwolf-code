package query

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/docedit"
	nativejq "github.com/lycaon/lycaon/internal/tools/native/jq"
	"github.com/mikefarah/yq/v4/pkg/yqlib"
)

// inPlaceSample is a document of one writable format whose layout and
// literals a printer would not reproduce.
type inPlaceSample struct {
	text string
	// scalars are yq paths to change; JSON, YAML and TOML derive them.
	scalars []string
	// members are yq paths to delete; derived like scalars.
	members []string
	// added creates a member that is not there; empty when the format's
	// documents have no place for one.
	added string
	// encoded marks a format whose whole text encodes one value.
	encoded bool
}

var inPlaceSamples = map[string]inPlaceSample{
	"json": {added: ".added", text: "{ \"ratio\": 3.10,\"big\":12345678901234567890.10,\n\t\"text\" : \"a\\u002fb \\ud800\",\n\t\"list\": [1.0, 2e3,[], {}],\n\t\"rows\": [ {\"z\": 1, \"a\": 1.50}, {\"a\": 2, \"z\": null} ],\n\n  \"off\": false }\n"},
	"yaml": {added: ".added", text: "%YAML 1.2\n---\n# settings\nratio:   3.10   # exact\nport: 0x1F\nbig: 1_000\n\n'quoted key': 'it''s'\ndouble: \"tab\\tend\"\nnone:\nempty: {}\nnothing: []\nflow: { b: 1.0,  a: [ 1.50, x ] }\n# above list\nlist:\n- 1.10\n# between\n-   name: one   # first\n    size: 2.0\n- - 5.10\n  - six\nbase: &base\n  image: api\n  level: 1.20\nweb:\n  <<: *base\n  own: 1e3\nwhen: 2024-01-02\nnote: |\n  keep  this\n    text\nlast: !Ref bucket\n---\n# second\nratio: 4.10\n...\n"},
	"toml": {added: ".added", text: "# settings\ntitle = 'raw'   # name\nratio = 3.10\nbig = 1_000\nhex = 0xFF\nwhen = 1979-05-27T07:32:00Z\nday = 1979-05-27\n\n[ server ]  # main\n  # the port\n  port   = 8080\n  tags = [ 'a',\n    'b', # second\n  ]\n  limits = { low = 1.0,  high = 2.50 }\n  dotted.key = 5.10\n\n[server.deep]\nx = 1.10\n\n[[bin]]\nname = \"one\"\n\n[[bin]]\nname = \"two\"\nsize = 1.20\n"},
	"csv":  {scalars: []string{".[0].size", ".[1].name"}, members: []string{".[0]", ".[2]"}, text: "name,size\n\"one\",3.10\ntwo,\"4.10\"\n\"three\",5.10\n"},
	"tsv":  {scalars: []string{".[0].size", ".[1].name"}, members: []string{".[0]", ".[2]"}, text: "name\tsize\n\"one\"\t3.10\ntwo\t4.10\nthree\t5.10\n"},
	"props": {scalars: []string{".server.port", ".server.ratio"}, members: []string{".server.ratio"}, added: ".server.added",
		text: "# settings\nserver.port=8080\n\n# exact\nserver.ratio : 3.10\nserver.name = api\n"},
	"ini": {scalars: []string{".server.port", ".server.ratio"}, members: []string{".server.ratio"}, added: ".server.added",
		text: "[server]\nport=8080\nratio =   3.10\nname = api\n\n[client]\nname=web\n"},
	"xml": {scalars: []string{".config.port", ".config.name"}, members: []string{".config.ratio"},
		text: "<config>\n    <name>api</name>\n    <ratio>3.10</ratio>\n    <port>8080</port>\n</config>\n"},
	"hcl": {scalars: []string{".port", ".ratio"}, members: []string{".ratio"},
		text: "port   = 8080\nratio = 3.10\nname = \"api\"\n"},
	"lua": {scalars: []string{".port", ".ratio"}, members: []string{".ratio"},
		text: "return {\n  port = 8080,\n  ratio = 3.10,\n    name = \"api\",\n};\n"},
	"kyaml": {scalars: []string{".port", ".server.ratio"}, members: []string{".server.ratio"},
		text: "---\n{\n  port:   8080,\n  server: {\n      ratio: 3.10,\n    name: \"api\",\n  },\n}\n"},
	"base64":    {encoded: true},
	"base64url": {encoded: true},
	"uri":       {encoded: true},
}

// edges are the ways a text may begin, break and end.
var edges = map[string]func(string) string{
	"plain":            func(s string) string { return s },
	"crlf":             func(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") },
	"byte order mark":  func(s string) string { return "\ufeff" + s },
	"no final newline": func(s string) string { return strings.TrimSuffix(s, "\n") },
}

const newLiteral = "7.250"

// An edit changes the bytes of what it names: every other byte is the
// source's, the new literal is the one given, and the same program changes
// nothing the second time.
func TestInPlaceEditsKeepEveryOtherByte(t *testing.T) {
	h := newHarness(t, nil)
	for _, format := range yqlib.Formats {
		name := format.FormalName
		if format.DecoderFactory == nil {
			continue
		}
		sample, known := inPlaceSamples[name]
		if !known {
			t.Errorf("no sample for the format %s", name)
			continue
		}
		if sample.encoded {
			continue
		}
		structured := name == "json" || name == "yaml" || name == "toml"
		for edge, shape := range edges {
			text := shape(sample.text)
			check := &inPlaceCheck{h: h, format: name, label: name + ", " + edge, text: text, optional: edge != "plain" && !structured}
			scalars, members := sample.scalars, sample.members
			if structured {
				scalars, members = documentPaths(t, name, text)
			}
			for _, path := range scalars {
				check.assigned(t, path)
			}
			for _, path := range members {
				check.deleted(t, path)
			}
			if sample.added != "" {
				check.addedMember(t, sample.added)
			}
		}
	}
}

type inPlaceCheck struct {
	h                   *harness
	format, label, text string
	// optional formats may refuse a text their reader cannot follow.
	optional bool
}

// run edits a fresh copy. It returns false for a permitted refusal, which
// must have left the file alone.
func (c *inPlaceCheck) run(t *testing.T, expression string) (string, bool) {
	t.Helper()
	c.h.write("sample", c.text)
	r := c.h.exec("", "yq", "-i", "-p", c.format, "-o", c.format, expression, "sample")
	if r.err != nil || r.result.Status != 0 {
		if c.h.disk("sample") != c.text {
			t.Errorf("%s: %s failed and changed the file", c.label, expression)
		}
		if !c.optional {
			t.Errorf("%s: %s refused: %v %s", c.label, expression, describe(r.err), r.stderr)
		}
		return "", false
	}
	return c.h.disk("sample"), true
}

func describe(err error) string {
	if reject := toolrejection.AsToolReject(err); reject != nil {
		return fmt.Sprintf("%s %v", reject.Code, reject.Data)
	}
	return fmt.Sprint(err)
}

func (c *inPlaceCheck) assigned(t *testing.T, path string) {
	t.Helper()
	expression := path + " = " + newLiteral
	got, ok := c.run(t, expression)
	if !ok {
		return
	}
	before, after, found := strings.Cut(got, newLiteral)
	if !found || !strings.HasPrefix(c.text, before) || !strings.HasSuffix(c.text[len(before):], after) {
		t.Errorf("%s: %s changed more than its value:\n%q\n%q", c.label, expression, c.text, got)
		return
	}
	if r := c.h.exec("", "yq", "-i", "-p", c.format, "-o", c.format, expression, "sample"); r.err != nil || c.h.disk("sample") != got {
		t.Errorf("%s: %s again gives %q after %q (%v)", c.label, expression, c.h.disk("sample"), got, describe(r.err))
	}
}

func (c *inPlaceCheck) deleted(t *testing.T, path string) {
	t.Helper()
	expression := "del(" + path + ")"
	if got, ok := c.run(t, expression); ok && (len(got) >= len(c.text) || shared(c.text, got) < len(got)) {
		t.Errorf("%s: %s took more than one run of bytes:\n%q\n%q", c.label, expression, c.text, got)
	}
}

func (c *inPlaceCheck) addedMember(t *testing.T, path string) {
	t.Helper()
	expression := path + " = " + newLiteral
	if got, ok := c.run(t, expression); ok && (!strings.Contains(got, newLiteral) || shared(c.text, got) < len(c.text) && c.format != "yaml") {
		t.Errorf("%s: %s added more than one run of bytes:\n%q\n%q", c.label, expression, c.text, got)
	}
}

// shared counts the bytes two texts have in common at their ends.
func shared(a, b string) int {
	n := min(len(a), len(b))
	lead := 0
	for lead < n && a[lead] == b[lead] {
		lead++
	}
	tail := 0
	for tail < n-lead && a[len(a)-1-tail] == b[len(b)-1-tail] {
		tail++
	}
	return lead + tail
}

// documentPaths lists a yq path for every scalar and every member of a
// document that no alias refers to.
func documentPaths(t *testing.T, format, text string) (scalars, members []string) {
	t.Helper()
	doc, err := nativejq.OpenDocument("sample", format, text)
	testutil.FailErr(t, "open the "+format+" sample", err)
	for i, root := range doc.Values() {
		within := ""
		if len(doc.Values()) > 1 {
			within = fmt.Sprintf("select(di == %d) | ", i)
		}
		var walk func(v *docedit.Value, path string, named bool)
		walk = func(v *docedit.Value, path string, named bool) {
			if path != "" && !named {
				members = append(members, "("+within+path+")")
			}
			named = v.Meta.Anchor != ""
			for _, m := range v.Members {
				if m.Key == "<<" {
					continue
				}
				next := fmt.Sprintf("%s[%q]", path, m.Key)
				if path == "" {
					next = "." + next
				}
				walk(m.Value, next, m.Value.Meta.Anchor != "")
			}
			for n, item := range v.Items {
				walk(item, fmt.Sprintf("%s[%d]", path, n), false)
			}
			if len(v.Members)+len(v.Items) == 0 && v.Kind != docedit.Sequence && v.Kind != docedit.Mapping {
				scalars = append(scalars, "("+within+path+")")
			}
		}
		walk(root, "", true)
	}
	return scalars, members
}
