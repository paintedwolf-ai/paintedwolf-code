package query

import "testing"

// Rows that print alike can be written differently. An edit reaches the row
// it names, or nothing is written.
func TestEqualRowsAreNotMistakenForEachOther(t *testing.T) {
	const text = "name,size\n\"a\",1\na,1\nb,2\n"
	h := newHarness(t, map[string]string{"rows.csv": text})
	for _, tc := range []struct{ expression, want string }{
		{".[0].size = 5", "name,size\n\"a\",5\na,1\nb,2\n"},
		{".[1].size = 5", "name,size\n\"a\",1\na,5\nb,2\n"},
		{"del(.[2])", "name,size\n\"a\",1\na,1\n"},
	} {
		h.write("rows.csv", text)
		h.exec("", "yq", "-i", tc.expression, "rows.csv").expect(t, tc.expression, "", 0)
		if got := h.disk("rows.csv"); got != tc.want {
			t.Errorf("%s = %q, want %q", tc.expression, got, tc.want)
		}
	}
	for _, expression := range []string{"del(.[0])", "del(.[1])"} {
		h.write("rows.csv", text)
		h.exec("", "yq", "-i", expression, "rows.csv").refused(t, expression, "JQ_EDIT_LOSSY")
		if got := h.disk("rows.csv"); got != text {
			t.Errorf("%s changed the file it refused: %q", expression, got)
		}
	}
}

type structuralEdit struct{ file, text, expression, want string }

// A program may add, move, rename and restyle; what it leaves alone keeps
// its bytes, and what it adds is laid out like its neighbours.
var structuralEdits = []structuralEdit{
	{"a.json", "{\"b\": [1.0, {\"z\": 1, \"a\": 2}]}\n", `.b += [3.10]`, "{\"b\": [1.0, {\"z\": 1, \"a\": 2}, 3.10]}\n"},
	{"a.json", "{\"b\": [1.0, {\"z\": 1, \"a\": 2}]}\n", `.b = [3.10] + .b`, "{\"b\": [3.10, 1.0, {\"z\": 1, \"a\": 2}]}\n"},
	{"a.json", "{\n  \"a\": 1.0\n}\n", `.b = {"c": [1]}`, "{\n  \"a\": 1.0,\n  \"b\": {\n    \"c\": [\n      1\n    ]\n  }\n}\n"},
	{"a.json", "{\n  \"a\": 1.0,\n  \"b\": 2\n}\n", `del(.b)`, "{\n  \"a\": 1.0\n}\n"},
	{"a.json", "{\"a\":1.0,\"b\":2}\n", `.z = 1 | .c = 2`, "{\"a\":1.0,\"b\":2,\"z\":1,\"c\":2}\n"},
	{"a.json", "{\"a\": 1.0, \"b\": 2}\n", `with_entries(.key |= sub("a", "c"))`, "{\"c\": 1.0, \"b\": 2}\n"},
	{"a.json", "{\"a\": [3.0, 1.0,  2]}\n", `.a |= sort`, "{\"a\": [1.0, 2,  3.0]}\n"},
	{"a.json", "{\"a\": {}}\n", `.a.b = 1`, "{\"a\": {\"b\": 1}}\n"},
	{"a.json", "{\"a\": [1]}\n", `.a = []`, "{\"a\": []}\n"},
	{"a.json", "[{\"z\": 1, \"a\": 1}, {\"a\": 2, \"z\": 2}]\n", `del(.[0])`, "[{\"a\": 2, \"z\": 2}]\n"},
	{"a.yaml", "a:\n  - 1.0\n  - 2 # two\n", `.a += [3.10]`, "a:\n  - 1.0\n  - 2 # two\n  - 3.10\n"},
	{"a.yaml", "a:\n- 1.0\n- 2\n", `.b = {"c": ["x"]}`, "a:\n- 1.0\n- 2\nb:\n  c:\n  - x\n"},
	{"a.yaml", "a: 1.0 # one\nb: 2\n", `.a = {"c": 1}`, "a: # one\n  c: 1\nb: 2\n"},
	{"a.yaml", "a: 1.0\n# about b\nb: 2\nc: 3\n", `del(.b)`, "a: 1.0\nc: 3\n"},
	{"a.yaml", "a: 1.0\nb: 2\n", `.b head_comment = "above"`, "a: 1.0\n# above\nb: 2\n"},
	{"a.yaml", "a: [1.0, 2]\nb: 2\n", `.a style = ""`, "a:\n  - 1.0\n  - 2\nb: 2\n"},
	{"a.yaml", "a:\n  - 1.0\nb: 2\n", `.a style = "flow"`, "a: [1.0]\nb: 2\n"},
	{"a.yaml", "a: &x 1.0\nb: *x\n", `.b = 2`, "a: &x 1.0\nb: 2\n"},
	{"a.yaml", "b: plain # b\na: 'quoted'\n", `sort_keys(.)`, "a: 'quoted'\nb: plain # b\n"},
	{"a.yaml", "b: plain\na: 1.0\n", `.b line_comment = "added"`, "b: plain # added\na: 1.0\n"},
	{"a.yaml", "b: plain\na: 1.0\n", `.b style = "double"`, "b: \"plain\"\na: 1.0\n"},
	{"a.yaml", "b: plain\na: 1.0\n", `.b tag = "!custom"`, "b: !custom plain\na: 1.0\n"},
	{"a.yaml", "b: plain\na: 1.0\n", `.b anchor = "anc"`, "b: &anc plain\na: 1.0\n"},
	{"a.yaml", "b: plain\na: 'quoted'\n", `.a = "new"`, "b: plain\na: 'new'\n"},
	{"a.yaml", "# zero\na: 1.0\n---\n# one\na: 2\n", `select(.a == 2) | .b = 1`, "# one\na: 2\nb: 1\n"},
	{"a.yaml", "", `.a = 1`, "a: 1\n"},
	{"a.yaml", "# only this\n", `.a = 1`, "# only this\na: 1\n"},
	{"a.toml", "a = 1.0 # one\n\n[t]\nb = 2\n", `.c = 3.10`, "a = 1.0 # one\nc = 3.10\n\n[t]\nb = 2\n"},
	{"a.toml", "a = 1.0\n\n[t]\nb = 2\n", `.t.c = {"d": 1}`, "a = 1.0\n\n[t]\nb = 2\n\n[t.c]\nd = 1\n"},
	{"a.toml", "[[t]]\nb = 1.0\n\n[[t]]\nb = 2\n", `.t += [{"b": 3}]`, "[[t]]\nb = 1.0\n\n[[t]]\nb = 2\n\n[[t]]\nb = 3\n"},
	{"a.toml", "[[t]]\nb = 1.0\n\n[[t]]\nb = 2\n", `del(.t[0])`, "[[t]]\nb = 2\n"},
	{"a.toml", "[[t]]\nb = 2 # two\n\n[[t]]\nb = 1.0\n", `.t |= reverse`, "[[t]]\nb = 1.0\n\n[[t]]\nb = 2 # two\n"},
	{"a.toml", "[t]\nb = 1.0\nc = 2\n\n[u]\nd = 1\n", `del(.t)`, "[u]\nd = 1\n"},
	{"a.toml", "a = [1.0, 2]\n", `.a += [3]`, "a = [1.0, 2, 3]\n"},
	{"a.toml", "a = { b = 1.0 }\n", `.a.c = "x"`, "a = { b = 1.0, c = \"x\" }\n"},
	{"a.toml", "b = 1.0 # b\na = 2\n", `sort_keys(.)`, "a = 2\nb = 1.0 # b\n"},
	{"a.toml", "t.a = 1.0\n", `.t.b = 2`, "t.a = 1.0\nt.b = 2\n"},
	{"a.toml", "a = 1.0\n", `.a line_comment = "one"`, "a = 1.0 # one\n"},
	{"a.csv", "name,size\na, 1.0\nb,2\n", `. += [{"name": "c", "size": 3}]`, "name,size\na, 1.0\nb,2\nc,3\n"},
}

func TestStructuralEditsKeepTheirNeighbours(t *testing.T) {
	h := newHarness(t, nil)
	for _, tc := range structuralEdits {
		h.write(tc.file, tc.text)
		r := h.exec("", "yq", "-i", tc.expression, tc.file)
		if got := h.disk(tc.file); r.err != nil || r.result.Status != 0 || got != tc.want {
			t.Errorf("%s of %q:\ngot  %q\nwant %q\n%s %s", tc.expression, tc.text, got, tc.want, describe(r.err), r.stderr)
		}
	}
}

// What the text cannot say is refused with the file untouched.
func TestUnsayableResultsAreRefused(t *testing.T) {
	h := newHarness(t, nil)
	for _, tc := range []struct{ file, text, expression, code string }{
		{"a.yaml", "a: &x\n  b: 1\nc: *x\n", `del(.a)`, "JQ_EDIT_LOSSY"},
		{"a.yaml", "a:\n  k: 1\n  k: 2\n", `.b = 3`, "JQ_EDIT_LOSSY"},
		{"a.json", "{\"a\": 1}\n", `.a line_comment = "x"`, "JQ_EDIT_LOSSY"},
		{"a.json", "{\"a\": 1}\n", `.a tag = "!x"`, "JQ_EDIT_ENCODE"},
		{"a.toml", "a = 1\n", `.a = null`, "JQ_EDIT_ENCODE"},
		{"a.toml", "a = 1\n", `.a = 9223372036854775808`, "JQ_EDIT_ENCODE"},
		{"a.toml", "[a]\nb = 1\n\n[c]\nd = 1\n", `sort_keys(.) | {"c": .c, "a": .a}`, "JQ_EDIT_LOSSY"},
	} {
		h.write(tc.file, tc.text)
		h.exec("", "yq", "-i", tc.expression, tc.file).refused(t, tc.expression, tc.code)
		if got := h.disk(tc.file); got != tc.text {
			t.Errorf("%s changed the file it refused: %q", tc.expression, got)
		}
	}
}
