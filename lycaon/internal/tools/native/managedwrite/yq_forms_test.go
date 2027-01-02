package managedwrite_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	"github.com/lycaon/lycaon/internal/toolrejection"
	nativejq "github.com/lycaon/lycaon/internal/tools/native/jq"
	"github.com/lycaon/lycaon/internal/tools/native/managedwrite"
)

const formSecret = `pa ss/Kp9+Tr2"zz-PartQ1w2E3r4`

var formParts = []string{"Kp9+Tr2", "PartQ1w2E3r4", "Kp9%2BTr2"}

func percent(text string) string { return strings.ReplaceAll(url.QueryEscape(text), "+", "%20") }

// Every ordinary way to put a secret into a structured file writes the value
// there, and shows its reference to the person who approves.
func TestYqPlacesASecretInEveryOrdinaryForm(t *testing.T) {
	const plain = "plain-replacement-value"
	basic := base64.StdEncoding.EncodeToString([]byte("user:" + formSecret))
	for name, form := range map[string]struct {
		words []string
		// want is the value of db afterwards.
		want map[string]any
	}{
		"whole":             {[]string{"--arg", "v", "$SECRET", ".db.key = $v"}, map[string]any{"key": formSecret}},
		"text around":       {[]string{"--arg", "v", "$SECRET", `.db.key = "Bearer " + $v`}, map[string]any{"key": "Bearer " + formSecret}},
		"interpolated":      {[]string{"--arg", "v", "$SECRET", `.db.key = "a-\($v)-\(.db.port)"`}, map[string]any{"key": "a-" + formSecret + "-1"}},
		"text in argument":  {[]string{"--arg", "v", "Bearer $SECRET", ".db.key = $v"}, map[string]any{"key": "Bearer " + formSecret}},
		"in the expression": {[]string{`.db.key = "Bearer $SECRET"`}, map[string]any{"key": "Bearer " + formSecret}},
		"ordinary argument": {[]string{"--arg", "u", "app", "--arg", "v", "$SECRET", `.db.user = $u | .db.key = $u + ":" + $v`}, map[string]any{"user": "app", "key": "app:" + formSecret}},
		"several secrets":   {[]string{"--arg", "a", "$SECRET", "--arg", "b", "$PLAIN", `.db.key = $a | .db.user = $b`}, map[string]any{"key": formSecret, "user": plain}},
		"two in one text":   {[]string{"--arg", "a", "$SECRET", "--arg", "b", "$PLAIN", `.db.key = $b + "/" + $a`}, map[string]any{"key": plain + "/" + formSecret}},
		"list append":       {[]string{"--arg", "v", "$SECRET", ".db.list += [$v]"}, map[string]any{"list": []any{"x", formSecret}}},
		"new list":          {[]string{"--arg", "v", "$SECRET", `.db.list = ["a", $v]`}, map[string]any{"list": []any{"a", formSecret}}},
		"object":            {[]string{"--arg", "v", "$SECRET", `.db.key = {"$v": $v, b: "c"}.b + $v`}, map[string]any{"key": "c" + formSecret}},
		"default":           {[]string{"--arg", "v", "$SECRET", ".db.key //= $v | .db.missing //= $v"}, map[string]any{"missing": formSecret}},
		"update":            {[]string{"--arg", "v", "$SECRET", `.db.user |= . + "-" + $v`}, map[string]any{"user": "a-" + formSecret}},
		"base64":            {[]string{"--arg", "v", "$SECRET", `.db.key = "Basic " + ("user:" + $v | @base64)`}, map[string]any{"key": "Basic " + basic}},
		"base64 text":       {[]string{"--arg", "v", "$SECRET", `.db.key = @base64 "Basic \("user:" + $v)"`}, map[string]any{"key": "Basic " + basic}},
		"uri":               {[]string{"--arg", "v", "$SECRET", `.db.key = "postgres://app:\($v|@uri)@db/x"`}, map[string]any{"key": "postgres://app:" + percent(formSecret) + "@db/x"}},
		"uri text":          {[]string{"--arg", "v", "$SECRET", `.db.key = @uri "postgres://app:\($v)@db/x"`}, map[string]any{"key": "postgres://app:" + percent(formSecret) + "@db/x"}},
		"encoded twice":     {[]string{"--arg", "v", "$SECRET", `.db.key = ("u:" + ($v | @uri) | @base64)`}, map[string]any{"key": base64.StdEncoding.EncodeToString([]byte("u:" + percent(formSecret)))}},
		"json text":         {[]string{"--arg", "v", "$SECRET", `.db.key = "{\"t\":" + ($v | tojson) + "}"`}, map[string]any{"key": `{"t":` + quoted(formSecret) + `}`}},
		"chosen item":       {[]string{"--arg", "v", "$SECRET", `(.db | select(.user | test("^a")) | .key) = $v`}, map[string]any{"key": formSecret}},
		"public work first": {[]string{"--arg", "v", "$SECRET", `.db.port += 1 | .db.key = $v | del(.db.user)`}, map[string]any{"key": formSecret, "user": nil}},
		"signed number":     {[]string{"--arg", "v", "$SECRET", `.db.key = ["x", $v][-1] | .db.port = -1`}, map[string]any{"key": formSecret, "port": -1}},
		"named":             {[]string{"--arg", "v", "$SECRET", `("user:" + $v) as $pair | .db.key = $pair`}, map[string]any{"key": "user:" + formSecret}},
	} {
		for format, file := range secretFiles {
			t.Run(format+"/"+name, func(t *testing.T) {
				run := newSecretRun(t, format, formSecret)
				run.write(t, strings.Replace(strings.Replace(file.text, "VALUE", `"placeholder"`, 1), "port = 1", "port = 1\nlist = [\"x\"]", 1))
				if format != "toml" {
					run.yq(t, "--arg", "unused", "", "--arg", "v", run.plain, `.db.list = ["x"] | .db.seen = $v`)
				}
				words := make([]string, len(form.words))
				for i, word := range form.words {
					words[i] = strings.NewReplacer("$SECRET", run.unusual, "$PLAIN", run.plain).Replace(word)
				}
				run.shown.Reset()
				run.yq(t, words...)
				var held map[string]map[string]any
				testutil.FailErr(t, "decode the file", file.decode(run.disk(t), &held))
				for key, want := range form.want {
					got, _ := json.Marshal(held["db"][key])
					expected, _ := json.Marshal(want)
					if string(got) != string(expected) {
						t.Errorf("db.%s holds another value (%d bytes for %d)", key, len(got), len(expected))
					}
				}
				shown := run.seen(t)
				exposure.Absent(t, shown, append(formParts, basic, basic[8:20])...)
				if !strings.Contains(shown, run.unusual) {
					t.Error("the approval does not name the secret")
				}
				exposure.Absent(t, run.matcher.RedactString(t.Context(), string(run.disk(t))), append(formParts, basic[8:20])...)
			})
		}
	}
}

func quoted(text string) string {
	out, _ := json.Marshal(text)
	return string(out)
}

// A comparison answers for the value, wherever its two sides come from.
func TestYqComparesAPlaceWithASecret(t *testing.T) {
	for name, tc := range map[string]struct {
		text, query, want string
		code              policycode.Code
	}{
		"same":            {"key: SECRET\nb: 1\n", "select(.key == $old) | .key = $new", "key: PLAIN\nb: 1\n", policycode.Code{}},
		"another place":   {"key: SECRET\nb: 1\n", "select($old == .key) | .b = $new", "key: SECRET\nb: PLAIN\n", policycode.Code{}},
		"other value":     {"key: different\n", "select(.key == $old) | .key = $new", "", policycode.JqEditEmpty},
		"list item":       {"l:\n  - k: x\n  - k: SECRET\n", "(.l[] | select(.k == $old) | .k) = $new", "l:\n  - k: x\n  - k: PLAIN\n", policycode.Code{}},
		"other items":     {"l:\n  - k: x\n  - k: SECRET\n", "(.l[] | select(.k != $old) | .k) = $new", "l:\n  - k: PLAIN\n  - k: SECRET\n", policycode.Code{}},
		"with text":       {"key: \"T SECRET\"\n", `select(.key == "T " + $old) | .key = $new`, "key: \"PLAIN\"\n", policycode.Code{}},
		"every document":  {"a: 1\n---\na: 2\n", ".a = $new", "a: PLAIN\n---\na: PLAIN\n", policycode.Code{}},
		"missing place":   {"key: 1\n", "select(.none == $old) | .key = $new", "", policycode.JqEditEmpty},
		"plain branch":    {"key: hello\nf: false\n", `select(.key == (if .f then $old else "hello" end)) | .key = $new`, "key: PLAIN\nf: false\n", policycode.Code{}},
		"own text":        {"key: 1\n", `.key = ("SECRET" | . == $old)`, "key: true\n", policycode.Code{}},
		"own wrong text":  {"key: 1\n", `.key = ("guess" | . == $old)`, "key: false\n", policycode.Code{}},
		"own list":        {"key: 1\n", `.key = (["g1", "SECRET"] | map(. == $old) | last)`, "key: true\n", policycode.Code{}},
		"own member":      {"key: 1\n", `.key = ({k: "SECRET"} | .k != $old)`, "key: false\n", policycode.Code{}},
		"secret first":    {"key: 1\n", `.key = ($old | . == "SECRET")`, "key: true\n", policycode.Code{}},
		"placed before":   {"key: 1\nsame: 1\n", `.key = $new | .same = (.key == "PLAIN")`, "key: PLAIN\nsame: true\n", policycode.Code{}},
		"itself":          {"key: 1\n", `.key = ($old == $old)`, "key: true\n", policycode.Code{}},
		"two secrets":     {"key: 1\n", `.key = ($old == $new)`, "key: false\n", policycode.Code{}},
		"other kind":      {"key: 1\n", `.key = (.key == $old)`, "key: false\n", policycode.Code{}},
		"no such program": {"key: 1\n", ".key = $new + (", "", policycode.JqQueryInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			run := newSecretRun(t, "yaml", "old-secret-PartQ1w2E3r4")
			fill := strings.NewReplacer("SECRET", "old-secret-PartQ1w2E3r4", "PLAIN", "plain-replacement-value")
			run.write(t, fill.Replace(tc.text))
			words := []string{"yq", "-i"}
			if strings.Contains(tc.query, "$old") {
				words = append(words, "--arg", "old", run.unusual)
			}
			query := fill.Replace(tc.query)
			if strings.Contains(query, "$new") {
				words = append(words, "--arg", "new", run.plain)
			}
			bound, fields := bindCommand(t, "yq", append(words, query, filepath.Base(run.path))...)
			request, err := managedwrite.ParseYqRequest(bound, fields)
			if err == nil {
				_, err = managedwrite.Execute(t.Context(), run.deps, run.tc, request)
			}
			want := tc.want
			if tc.code != (policycode.Code{}) {
				want = tc.text
				if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != tc.code {
					t.Fatalf("refused with %v, want %s", err, tc.code)
				}
				exposure.Absent(t, err.Error(), "PartQ1w2E3r4")
			} else {
				testutil.FailErr(t, "run yq", err)
			}
			if got := string(run.disk(t)); got != fill.Replace(want) {
				t.Errorf("the file has other text (%d bytes for %d)", len(got), len(fill.Replace(want)))
			}
		})
	}
}

// What an expression could tell about a secret is refused before the secret is
// looked up, and the refusal names the part that asks for it.
func TestYqRefusesToLookIntoASecret(t *testing.T) {
	env := newManagedWriteTestEnv(t)
	path := filepath.Join(env.root, "c.yaml")
	const text = "a: x\nb: {c: y}\n"
	testutil.FailErr(t, "write the file", os.WriteFile(path, []byte(text), 0o600))
	for query, want := range map[string]struct{ problem, expression string }{
		".a = ($v | length)":            {"inspects", "length"},
		".a = ($v | .[0:4])":            {"inspects", ".[0:4]"},
		".a = $v[0:4]":                  {"inspects", "$v[0:4]"},
		`.a = ($v | test("^a"))`:        {"inspects", `test("^a")`},
		".a = ($v | ascii_upcase)":      {"inspects", "ascii_upcase"},
		`.a = ($v | split(":") | .[0])`: {"inspects", `split(":")`},
		".a = $v | .n = (.a | length)":  {"inspects", "length"},
		".a = ($v > \"m\")":             {"inspects", `$v > "m"`},
		".a = ([$v, \"m\"] | sort)":     {"inspects", "sort"},
		"def f: length; .a = ($v | f)":  {"defines", "def f: length; .a = ($v | f)"},
		".[$v] = 1":                     {"key", ".[$v]"},
		".b = {($v): 1}":                {"key", "($v)"},
		".a = $v | .b[.a] = 1":          {"key", ".b[.a]"},
		".a = ($v | @base64d)":          {"encoding", "@base64d"},
		".a = ($v | @sh)":               {"encoding", "@sh"},
		".a = ([$v] | @json)":           {"structure", ".a = ([$v] | @json)"},
		`.a = "x"`:                      {"unused", "$v"},
		// A sign makes a calculation no less of one.
		".a = $v | .n = .[-(.a | length)]":                        {"key", ".[-(.a | length)]"},
		".a = $v | .n = {(-(.a | length)): 1}":                    {"key", "(-(.a | length))"},
		".a = $v | .n = has(-(.a | length))":                      {"inspects", "has(-(.a | length))"},
		`.a = $v | .n = .[-(if .a == "guess" then 0 else 1 end)]`: {"key", `.[-(if .a == "guess" then 0 else 1 end)]`},
		".a = ($v | -.)": {"inspects", "-."},
	} {
		t.Run(query, func(t *testing.T) {
			calls := env.resolveCalls.Load()
			bound, fields := bindCommand(t, "yq", "yq", "-i", "--arg", "v", env.newRef, query, "c.yaml")
			request, err := managedwrite.ParseYqRequest(bound, fields)
			if err == nil {
				_, err = managedwrite.Execute(t.Context(), env.deps, env.tc, request)
			}
			disk, readErr := os.ReadFile(path)
			testutil.FailErr(t, "read the file", readErr)
			var reject *toolrejection.ToolReject
			if !errors.As(err, &reject) || reject.Code != policycode.SecretValueOpaque {
				t.Fatalf("refused with %v, want SECRET_VALUE_OPAQUE", err)
			}
			if want.problem != "inspects" && reject.Data["secret_expression_"+want.problem] != true || reject.Data["secret_expression"] != want.expression {
				t.Errorf("the refusal says %v, want %q (%s)", reject.Data, want.expression, want.problem)
			}
			if string(disk) != text || env.resolveCalls.Load() != calls {
				t.Errorf("changed the file or looked up the secret (%d times)", env.resolveCalls.Load()-calls)
			}
		})
	}
}

// An error names the operation and the types. A cut quotation of a value in
// the file would pass every screen.
func TestYqErrorsQuoteNoValueOfTheFile(t *testing.T) {
	env := newManagedWriteTestEnv(t)
	path := filepath.Join(env.root, "e.yaml")
	testutil.FailErr(t, "write the file", os.WriteFile(path, []byte("b: PartQ1w2E3r4t5Y6\nn: 1\nl: [PartQ1w2E3r4t5Y6]\n"), 0o600))
	for query, want := range map[string]string{
		".b + 1 | .k = $v":                        "string and number cannot be added",
		"(.n | keys) | .k = $v":                   "number has no keys",
		"(.b | tonumber) | .k = $v":               "string cannot be parsed as a number",
		".l[.b] | .k = $v":                        "Cannot index array with string",
		"(.b | .[]) | .k = $v":                    "Cannot iterate over string",
		"(.b | error) | .k = $v":                  "error raised with string",
		"({(.b): 1} | .[.l[0]] | .x.y) | .k = $v": "",
		"(.b | fromjson) | .k = $v":               "fromjson cannot be applied to: string",
		"(.b | ltrimstr(1) | .a) | .k = $v":       "ltrimstr(number) cannot be applied to: string",
		"({} | .[.a]) | .k = $v":                  "",
		"(.b | split(1)) | .k = $v":               "",
		"(.l | implode) | .k = $v":                "",
		"(.b | @csv) | .k = $v":                   "",
		"(.b | sub(1; \"x\")) | .k = $v":          "",
		"(.b | strptime(\"%Y\")) | .k = $v":       "",
		"(.l | map(-.)) | .k = $v":                "string cannot be negated",
		"(.b / 0) | .k = $v":                      "string and number cannot be divided",
		"(.n / 0) | .k = $v":                      "number and number cannot be divided because the divisor is zero",
		"(.b | path(. + \"x\" | .[0])) | .k = $v": "",
	} {
		t.Run(query, func(t *testing.T) {
			bound, fields := bindCommand(t, "yq", "yq", "-i", "--arg", "v", env.newRef, query, "e.yaml")
			request, err := managedwrite.ParseYqRequest(bound, fields)
			testutil.FailErr(t, "parse", err)
			_, err = managedwrite.Execute(t.Context(), env.deps, env.tc, request)
			var failed *nativejq.QueryError
			if !errors.As(err, &failed) {
				t.Fatalf("ended with %v, want an error of the expression", err)
			}
			if want != "" && err.Error() != want {
				t.Errorf("the error says %q, want %q", err, want)
			}
			exposure.Absent(t, err.Error(), "PartQ1")
		})
	}
}

// An expression without an end stops at the limits of the command, before the
// secret is looked up.
func TestYqStopsAProgramAtItsLimits(t *testing.T) {
	env := newManagedWriteTestEnv(t)
	path := filepath.Join(env.root, "e.yaml")
	testutil.FailErr(t, "write the file", os.WriteFile(path, []byte("k: 1\n"), 0o600))
	env.deps.Program = managedwrite.ProgramLimits{Outputs: 50, Elapsed: 50 * time.Millisecond}
	for query, limit := range map[string]string{
		"repeat(.) | .k = $v":       "query_outputs",
		"until(false; .) | .k = $v": "query_elapsed_ms",
	} {
		t.Run(limit, func(t *testing.T) {
			calls := env.resolveCalls.Load()
			bound, fields := bindCommand(t, "yq", "yq", "-i", "--arg", "v", env.newRef, query, "e.yaml")
			request, err := managedwrite.ParseYqRequest(bound, fields)
			testutil.FailErr(t, "parse", err)
			_, err = managedwrite.Execute(t.Context(), env.deps, env.tc, request)
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != policycode.CommandLimitExceeded || reject.Data["limit_id"] != limit {
				t.Fatalf("ended with %v, want the limit %s", err, limit)
			}
			if env.resolveCalls.Load() != calls {
				t.Error("the secret was looked up")
			}
		})
	}
}
