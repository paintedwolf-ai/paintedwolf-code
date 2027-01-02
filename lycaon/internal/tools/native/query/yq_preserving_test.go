package query

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// An explicit conversion prints the document in the other format.
func TestYqInPlaceConvertsToAnotherFormat(t *testing.T) {
	h := newHarness(t, map[string]string{"convert.yaml": "port: 8080\n"})
	r := h.exec("", "yq", "-i", "-o", "json", ".port = 9090", "convert.yaml")
	r.expect(t, "yq -i -o json", "", 0)
	if got := h.disk("convert.yaml"); !strings.Contains(got, `"port": 9090`) || r.result.EffectCertainty != toolcontract.EffectCompleted {
		t.Fatalf("convert.yaml = %q, result %+v", got, r.result)
	}
}

// A stated member that is written twice, however it is escaped, has no one
// value to edit.
func TestYqInPlaceRefusesDuplicateJSONMembers(t *testing.T) {
	h := newHarness(t, nil)
	for _, text := range []string{
		"{\"a\":1,\"a\":2,\"other\":\"keep\"}\n",
		"{\"nested\":{\"k\":1,\"k\":2},\"other\":\"keep\"}\n",
		"{\"a\":1,\"\\u0061\":2,\"other\":\"keep\"}\n",
	} {
		for _, argv := range [][]string{{"yq", "-i"}, {"yq", "-i", "-P"}, {"yq", "-i", "-I", "4"}} {
			h.write("dup.json", text)
			h.exec("", append(argv, `.other = "x"`, "dup.json")...).refused(t, strings.Join(argv, " "), "JQ_EDIT_LOSSY")
			if got := h.disk("dup.json"); got != text {
				t.Errorf("%v changed the file it refused: %q", argv, got)
			}
		}
	}
}

// A request to print the whole document again keeps its number literals, and
// is refused when it would drop comments.
func TestYqInPlaceReprintsOnlyWithoutLoss(t *testing.T) {
	const numbers = "{\"flag\":false,\"tenth\":0.10,\"exp\":1e2,\"precise\":12345678901234567890.123456789}\n"
	const commented = "[a]\n# keep\nb = 1\n"
	h := newHarness(t, map[string]string{"nums.json": numbers, "commented.toml": commented})
	h.exec("", "yq", "-i", "-I", "4", ".flag = true", "nums.json").expect(t, "yq -i -I 4", "", 0)
	if got, want := h.disk("nums.json"), "{\n    \"flag\": true,\n    \"tenth\": 0.10,\n    \"exp\": 1e2,\n    \"precise\": 12345678901234567890.123456789\n}\n"; got != want {
		t.Errorf("-I 4 = %q, want %q", got, want)
	}
	for _, argv := range [][]string{{"yq", "-i", "-P"}, {"yq", "-i", "-I", "4"}, {"yq", "-i", "-N"}} {
		h.exec("", append(argv, ".a.b = 2", "commented.toml")...).refused(t, strings.Join(argv, " "), "JQ_EDIT_LOSSY")
		if got := h.disk("commented.toml"); got != commented {
			t.Errorf("%v changed the file it refused: %q", argv, got)
		}
	}
}

// A program sees members in the order the file states them, in every object.
func TestYqInPlaceSeesSourceKeyOrder(t *testing.T) {
	h := newHarness(t, map[string]string{"rows.json": "{\"rows\":[{\"z\":1,\"a\":2},{\"a\":3,\"z\":4}]}\n"})
	h.exec("", "yq", "eval-all", "-i", `.picked = [.rows[] | keys | .[0]]`, "rows.json").expect(t, "yq eval-all -i", "", 0)
	if got, want := h.disk("rows.json"), "{\"rows\":[{\"z\":1,\"a\":2},{\"a\":3,\"z\":4}],\"picked\":[\"z\",\"a\"]}\n"; got != want {
		t.Fatalf("rows.json = %q, want %q", got, want)
	}
}

func TestYqInPlaceUnsupportedSameFormatAndIndentBudget(t *testing.T) {
	numJSON := "{\"precise\":12345678901234567890.123456789,\"flag\":false}\n"
	h := newHarness(t, map[string]string{
		"a.json":      numJSON,
		"b.json":      "{\"extra\":1}\n",
		"config.yaml": "flag: false\n",
		"config.toml": "[app]\nflag = false\n",
		"nested.json": "{\"a\":{\"b\":{\"c\":1,\"d\":2,\"e\":3}}}\n",
	})

	// -0 NUL separators are invalid in JSON, YAML, and TOML and must be refused
	// before any mutation.
	for _, tc := range []struct {
		file string
		expr string
	}{
		{"a.json", ".flag = true"},
		{"config.yaml", ".flag = true"},
		{"config.toml", ".app.flag = true"},
	} {
		before := h.disk(tc.file)
		h.exec("", "yq", "-i", "-0", tc.expr, tc.file).refused(t, "-0 "+tc.file, "COMMAND_OPERAND_INVALID")
		if got := h.disk(tc.file); got != before {
			t.Fatalf("%s mutated despite -0 refusal: %q", tc.file, got)
		}
	}

	// A JSON file holds one value; merging a second file into it is one.
	before := h.disk("a.json")
	h.exec("", "yq", "-i", ".flag = true", "a.json", "b.json").refused(t, "two JSON results", "JQ_EDIT_RESULT_COUNT")
	if got := h.disk("a.json"); got != before {
		t.Fatalf("a.json changed despite the refusal: %q", got)
	}
	h.exec("", "yq", "eval-all", "-i", "select(fi == 0) * select(fi == 1)", "a.json", "b.json").expect(t, "merge two files", "", 0)
	if got, want := h.disk("a.json"), strings.Replace(before, "false", "false,\"extra\":1", 1); got != want {
		t.Fatalf("merged a.json = %q, want %q", got, want)
	}

	// Huge -I must be refused before strings.Repeat allocation.
	beforeHuge := h.disk("a.json")
	h.exec("", "yq", "-i", "-I", "100000000", ".flag = true", "a.json").refused(t, "huge -I", "COMMAND_LIMIT_EXCEEDED")
	if got := h.disk("a.json"); got != beforeHuge {
		t.Fatalf("a.json mutated despite huge -I refusal: %q", got)
	}
	beforeYAML := h.disk("config.yaml")
	h.exec("", "yq", "-i", "-I", "100000000", ".flag = true", "config.yaml").refused(t, "huge -I yaml", "COMMAND_LIMIT_EXCEEDED")
	if got := h.disk("config.yaml"); got != beforeYAML {
		t.Fatalf("config.yaml mutated despite huge -I refusal: %q", got)
	}

	// Moderate -I that fits alone but exceeds whole_file_bytes under nesting
	// must be refused mid-encoding before allocating past the budget.
	h.owners.limitOverride = map[string]int64{"whole_file_bytes": 128}
	beforeNested := h.disk("nested.json")
	h.exec("", "yq", "-i", "-I", "40", ".a.b.c = 9", "nested.json").refused(t, "nested over-budget -I", "COMMAND_LIMIT_EXCEEDED")
	if got := h.disk("nested.json"); got != beforeNested {
		t.Fatalf("nested.json mutated despite over-budget indent refusal: %q", got)
	}
}
