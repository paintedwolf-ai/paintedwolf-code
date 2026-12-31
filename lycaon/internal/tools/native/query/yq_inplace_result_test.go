package query

import (
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

var numberDocuments = map[string]string{
	"n.json": "{\n  \"ratio\": 3.10,\n  \"list\": [0.1, 1.50, 1E+2, 0.10],\n  \"long\": 1234567890.123456789012345,\n  \"mode\": 7\n}\n",
	"n.yaml": "ratio: 3.10\nlist: [0.1, 1.50, 1e+2, 0.10]\nlong: 1234567890.123456789012345\noctal: 0644\nmarked: 0o644\nhex: 0x1A\npadded: 010.5\nmode: 7\n",
	"n.toml": "ratio = 3.10\nlist = [0.1, 1.50, 1e+2, 0.10]\nlong = 1234567890.123456789012345\noctal = 0o644\nhex = 0x1A\nmode = 7\n",
}

// A change to one number leaves the spelling of every other one, in either
// language and beside each option that only one of them has.
func TestInPlaceEditsKeepOtherNumbers(t *testing.T) {
	h := newHarness(t, nil)
	for file, text := range numberDocuments {
		for _, argv := range [][]string{
			{"yq", "-i", ".mode = 8"}, {"yq", "ea", "-i", ".mode = 8"}, {"yq", "-i", "-e", ".mode = 8"},
			{"yq", "-i", "-y", ".mode = 8"}, {"yq", "-i", "-Y", ".mode = 8"}, {"yq", "-i", "--arg", "v", "8", ".mode = ($v|tonumber)"},
			{"yq", "-i", "--argjson", "v", "8", ".mode = $v"},
			{"yq", "-i", ".list[0] = 0.2"}, {"yq", "-i", "--args", ".list[0] = 0.2"},
		} {
			if yaml := argv[2] == "-y" || argv[2] == "-Y"; yaml && !strings.HasSuffix(file, ".yaml") {
				continue
			}
			want := strings.Replace(text, "[0.1", "[0.2", 1)
			if !strings.Contains(strings.Join(argv, " "), ".list") {
				want = strings.NewReplacer("mode: 7", "mode: 8", "mode = 7", "mode = 8", "\"mode\": 7", "\"mode\": 8").Replace(text)
			}
			// --args takes every later operand, so the file stands before it.
			words := append(append([]string{}, argv...), file)
			if argv[2] == "--args" {
				words = []string{"yq", "-i", argv[3], file, "--args"}
			}
			h.write(file, text)
			r := h.exec("", words...)
			if got := h.disk(file); r.err != nil || r.result.Status != 0 || got != want {
				t.Errorf("%v %s = %q, status %d, %v\nwant %q", argv, file, got, r.result.Status, r.err, want)
			}
		}
	}
}

// numbersByValue spells every number of yq's print one way. yq prints a literal
// it was given with its leading zeros also where the format has none, and
// reads such an integer as decimal.
func numbersByValue(print string) string {
	return numberToken.ReplaceAllStringFunc(print, func(text string) string {
		if n, ok := new(big.Int).SetString(text, 10); ok {
			return n.String()
		}
		if f, err := strconv.ParseFloat(text, 64); err == nil {
			return strconv.FormatFloat(f, 'g', -1, 64)
		}
		return text
	})
}

var numberToken = regexp.MustCompile(`[-+]?\b[0-9][0-9a-zA-Z_.]*(?:[eE][-+][0-9]+)?\b`)

// A file edited in place reads as what the same program prints without -i.
func TestInPlaceEditsGiveWhatTheProgramPrints(t *testing.T) {
	h := newHarness(t, nil)
	for file, text := range numberDocuments {
		for _, expression := range []string{
			`.a = 0755`, `.a = 0o755`, `.a = 0x1F`, `.a = 0899`, `.a = -012`, `.a = 010.5`, `.a = 1_000`, `.a = 007`,
			`.mode = 0755`, `.list += [0755]`, `.a = {"b": [0755, "0755"]}`, `.a = "0755"`,
			`.a = 3.10`, `.a = 1e3`, `.mode += 1`, `.ratio *= 2`, `del(.ratio)`, `.a = "2024-01-02"`, `.a = true`,
		} {
			h.write(file, text)
			printed := h.exec("", "yq", expression, file)
			r := h.exec("", "yq", "-i", expression, file)
			after := h.exec("", "yq", ".", file)
			if printed.result.Status != 0 {
				if r.err == nil && r.result.Status == 0 {
					t.Errorf("%s %s fails without -i (%s) and wrote %q", expression, file, printed.stderr, h.disk(file))
				}
				continue
			}
			if r.err != nil || r.result.Status != 0 || numbersByValue(after.stdout) != numbersByValue(printed.stdout) {
				t.Errorf("%s %s: %v\nin place %q\nprinted  %q", expression, file, r.err, after.stdout, printed.stdout)
			}
		}
	}
}

// A program without a result has nothing to write. The file keeps its bytes,
// however the result would have been printed.
func TestAProgramWithoutAResultLeavesTheFile(t *testing.T) {
	h := newHarness(t, nil)
	files := map[string]string{"a.csv": "name,size\na,1\n", "a.xml": "<a>1</a>\n", "a.properties": "a = 1\n"}
	for file, text := range numberDocuments {
		files[file] = text
	}
	for file, text := range files {
		for _, argv := range [][]string{
			nil, {"-I", "4"}, {"-P"}, {"-N"}, {"-o", "json"}, {"-o", "yaml"}, {"-o", "props"}, {"-e"},
			{"-c"}, {"-S"}, {"--tab"}, {"-a"}, {"-s"}, {"-e", "-c"}, {"-y"}, {"-Y"}, {"--arg", "v", "1"},
		} {
			python := pythonYqWords(argv)
			if python && !strings.HasPrefix(file, "n.") {
				continue
			}
			words := append([]string{"yq", "-i"}, argv...)
			h.write(file, text)
			words = append(words, map[bool]string{true: "empty", false: ".nothing[]"}[python], file)
			r := h.exec("", words...)
			if got := h.disk(file); got != text || r.result.EffectCertainty == toolcontract.EffectCompleted || r.err == nil && r.result.Status == 0 {
				t.Errorf("%v left %q, status %d, %v", words, got, r.result.Status, r.err)
			}
		}
	}
}

func pythonYqWords(words []string) bool {
	for _, word := range words {
		for _, flag := range pythonYqFlags {
			if word == flag {
				return true
			}
		}
	}
	return false
}

// -e without a result other than null and false, and a program that fails at
// any document, are failures that write nothing.
func TestAFailedProgramLeavesTheFile(t *testing.T) {
	const text = "a: 1\n---\na: {b: 2}\n---\na: 3\n"
	h := newHarness(t, map[string]string{"m.yaml": text})
	silent := h.exec("", "yq", "-i", "-e", "-y", ".missing", "m.yaml")
	if got := h.disk("m.yaml"); got != text || silent.err != nil || silent.result.Status != 1 {
		t.Errorf("python yq -e left %q, status %d, %v", got, silent.result.Status, silent.err)
	}
	for _, words := range [][]string{
		{"yq", "-i", "-e", ".missing"}, {"yq", "-i", "-e", "-P", ".a = 2 | false"},
		{"yq", "-i", "-y", ".a.b"}, {"yq", "-i", "-s", "-y", ".[0].a.b"}, {"yq", "-i", "-y", `if .a == 3 then error("no") else .a = 2 end`},
		{"yq", "-i", ".a["},
	} {
		r := h.exec("", append(words, "m.yaml")...)
		if got := h.disk("m.yaml"); got != text || r.err != nil || r.result.Status == 0 || r.stderr == "" {
			t.Errorf("%v left %q, status %d, stderr %q, %v", words, got, r.result.Status, r.stderr, r.err)
		}
	}
}

// Each option of python yq that fits the file's format means in place what it
// means without -i. A layout that the options ask for is the file's text;
// otherwise its values are.
func TestPythonYqOptionsMeanTheSameInPlace(t *testing.T) {
	h := newHarness(t, map[string]string{"values.json": "[1]\n"})
	for file, of := range map[string]struct {
		text    string
		options [][]string
	}{
		"a.yaml": {"b: 3.10\na:\n  - x\n  - é\n", [][]string{
			{"-y"}, {"-Y"}, {"-S", "-y"}, {"-c", "-y"}, {"--tab", "-y"}, {"-a", "-y"}, {"-s", "-y"}, {"-y", "-r"}, {"--raw-output0", "-y"},
			{"-y", "-e"}, {"-y", "--arg", "v", "1"}, {"-y", "--argjson", "v", "1"}, {"--indent", "3", "-y"},
			{"-y", "--slurpfile", "v", "values.json"}, {"-y", "--rawfile", "v", "values.json"}, {"-n", "-y"},
		}},
		"a.json": {"{\"b\": 3.10, \"a\": [\"x\", \"é\"]}\n", [][]string{
			{"-c"}, {"-S"}, {"--tab"}, {"-a", "-c"}, {"-s", "-c"}, {"-s"}, {"-c", "-r"}, {"-c", "--indent", "3"}, {"-n", "-c"},
		}},
	} {
		for _, options := range of.options {
			h.write(file, of.text)
			words := append(append([]string{"yq"}, options...), "[., 1]", file)
			printed := h.exec("", words...)
			r := h.exec("", append([]string{"yq", "-i"}, words[1:]...)...)
			got := h.disk(file)
			if r.err != nil || r.result.Status != 0 || printed.result.Status != 0 {
				t.Errorf("%v %s: status %d and %d, stderr %q, %v", options, file, r.result.Status, printed.result.Status, r.stderr, r.err)
				continue
			}
			if got == printed.stdout {
				continue
			}
			inFile := h.exec("", "yq", "-c", ".", file)
			h.write("printed.yaml", printed.stdout)
			if inPrint := h.exec("", "yq", "-c", ".", "printed.yaml"); inFile.stdout != inPrint.stdout {
				t.Errorf("%v %s in place %q\nprints %q", options, file, got, printed.stdout)
			}
		}
	}
}

// A file keeps its format and what stands in it beside the values. An option
// whose output is another format, or no document at all, is refused unless -y
// asks for YAML by name.
func TestPythonYqInPlaceKeepsTheFormat(t *testing.T) {
	h := newHarness(t, nil)
	files := map[string]string{
		"a.yaml": "# top\nb: 3.10 # why\na: 1\n",
		"a.toml": "# top\nb = 3.10 # why\na = 0x1F\n",
		"a.json": "{\"b\": 3.10,   \"a\": 1}\n",
	}
	for file, text := range files {
		for _, option := range []string{"-S", "-c", "--tab", "-a", "-s", "--stream", "--raw-output0", "-R"} {
			fits := file == "a.json" && option != "--raw-output0" && option != "-R"
			if !fits {
				h.write(file, text)
				h.exec("", "yq", "-i", option, ".", file).refused(t, option+" "+file, "COMMAND_OPERAND_INVALID")
				if got := h.disk(file); got != text {
					t.Errorf("%s left %s as %q", option, file, got)
				}
			}
			if file != "a.yaml" || option == "-S" || option == "-s" || option == "--stream" || option == "-R" {
				continue
			}
			// With -y the file is edited where it stands.
			h.exec("", "yq", "-i", option, "-y", ".b = 4", file).expect(t, option+" -y", "", 0)
		}
		// These only name values, so the edit is the ordinary one.
		for _, options := range [][]string{{"--arg", "v", "1"}, {"--argjson", "v", "1"}, {"--indent", "2", "--arg", "v", "1"}} {
			h.write(file, text)
			h.exec("", append(append([]string{"yq", "-i"}, options...), ".b = 4", file)...).expect(t, strings.Join(options, " "), "", 0)
			if got, want := h.disk(file), strings.Replace(text, "3.10", "4", 1); got != want {
				t.Errorf("%v left %s as %q, want %q", options, file, got, want)
			}
		}
	}
	for file, text := range map[string]string{
		"twice.json": "{\"a\": 1, \"a\": 2}\n", "a.toml": files["a.toml"],
	} {
		for _, option := range []string{"-S", "-c", "--tab", "-a", "-s", "--stream", "-y", "-Y"} {
			if file == "a.toml" && option != "-y" && option != "-Y" {
				continue
			}
			h.write(file, text)
			h.exec("", "yq", "-i", option, ".", file).refused(t, option+" "+file, "JQ_EDIT_LOSSY")
			if got := h.disk(file); got != text {
				t.Errorf("%s left %s as %q", option, file, got)
			}
		}
	}
	// One document does not become several.
	h.write("a.json", files["a.json"])
	h.exec("", "yq", "-i", "-c", ".a, .b", "a.json").refused(t, "two results", "JQ_EDIT_RESULT_COUNT")
	// YAML is no sound content of a .json file, so its syntax check refuses it.
	for _, option := range []string{"-y", "-Y"} {
		h.exec("", "yq", "-i", option, "[., 1]", "a.json").refused(t, option+" a.json", "MUTATION_BROKE_PARSE")
	}
	if got := h.disk("a.json"); got != files["a.json"] {
		t.Errorf("a refused edit left a.json as %q", got)
	}
	// -y converts a file whose values are all it holds.
	h.write("plain.toml", "b = 0x1F\n[t]\na = \"x\"\n")
	h.exec("", "yq", "-i", "-y", ".", "plain.toml").expect(t, "-y on TOML", "", 0)
	if got := h.exec("", "yq", "-c", ".", "plain.toml"); !strings.Contains(h.disk("plain.toml"), "b: 31") {
		t.Errorf("-y wrote %q, read as %q", h.disk("plain.toml"), got.stdout)
	}
}

// -S orders the keys of YAML output too, and in place the lines move with
// their comments.
func TestPythonYqSortsYAMLKeys(t *testing.T) {
	const text = "b: 1 # one\na: 2 # two\n"
	h := newHarness(t, map[string]string{"s.yaml": text})
	h.exec("", "yq", "-S", "-y", ".", "s.yaml").expect(t, "yq -S -y", "a: 2\nb: 1\n", 0)
	h.exec("", "yq", "-i", "-S", "-y", ".", "s.yaml").expect(t, "yq -i -S -y", "", 0)
	if got, want := h.disk("s.yaml"), "a: 2 # two\nb: 1 # one\n"; got != want {
		t.Errorf("s.yaml = %q, want %q", got, want)
	}
}

// yq writes its first file and python yq each of them.
func TestInPlaceWritesTheFilesOfItsLanguage(t *testing.T) {
	h := newHarness(t, map[string]string{"one.yaml": "a: 1\n", "two.yaml": "a: 1\n"})
	h.exec("", "yq", "eval-all", "-i", "select(fi == 0) | .a = 2", "one.yaml", "two.yaml").expect(t, "yq", "", 0)
	if one, two := h.disk("one.yaml"), h.disk("two.yaml"); one != "a: 2\n" || two != "a: 1\n" {
		t.Errorf("yq wrote %q and %q", one, two)
	}
	h.exec("", "yq", "-i", "-y", ".a = 3", "one.yaml", "two.yaml").expect(t, "python yq", "", 0)
	if one, two := h.disk("one.yaml"), h.disk("two.yaml"); one != "a: 3\n" || two != "a: 3\n" {
		t.Errorf("python yq wrote %q and %q", one, two)
	}
}
