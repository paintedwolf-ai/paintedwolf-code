package query

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// TestYqInPlacePreservesJSONYAMLAndTOMLAndRefusesLossy reuses jq-edit's format
// fixtures (including commented TOML and YAML custom tag refusals) for ordinary
// nonsecret yq -i writes while preserving explicit format-conversion semantics.
func TestYqInPlacePreservesJSONYAMLAndTOMLAndRefusesLossy(t *testing.T) {
	yamlSource := "# service settings\nname: api # the service\nversion: 1.0\nport: 8080\n"
	tomlSource := "[package]\nname = \"demo\"\nversion = \"0.1.0\"\nratio = 1.0\n"
	h := newHarness(t, map[string]string{
		"settings.json":  "{\"enabled\":false,\"n\":1.50}\n",
		"svc.yaml":       yamlSource,
		"Cargo.toml":     tomlSource,
		"tagged.yaml":    "ref: !Ref bucket\n",
		"anchored.yaml":  "base: &b\n  x: 1\nchild: *b\n",
		"commented.toml": "[a]\n# keep\nb = 1\n",
		"convert.yaml":   "port: 8080\n",
	})

	// Same-format JSON preserves compact layout and exact number literals (1.50).
	r := h.exec("", "yq", "-i", ".enabled = true", "settings.json")
	r.expect(t, "yq -i json", "", 0)
	if got := h.disk("settings.json"); got != "{\"enabled\":true,\"n\":1.50}\n" {
		t.Fatalf("json literals or layout changed: %q", got)
	}
	if r.result.EffectCertainty != toolcontract.EffectCompleted {
		t.Fatalf("expected EffectCompleted, got %+v", r.result)
	}

	// Same-format YAML preserves comments and literals.
	h.exec("", "yq", "-i", ".port = 9090", "svc.yaml").expect(t, "yq -i yaml", "", 0)
	if got := h.disk("svc.yaml"); got != strings.Replace(yamlSource, "8080", "9090", 1) {
		t.Fatalf("yaml comments or literals lost: %q", got)
	}

	// Same-format TOML preserves structure and literals.
	h.exec("", "yq", "-i", `.package.version = "0.2.0"`, "Cargo.toml").expect(t, "yq -i toml", "", 0)
	if got := h.disk("Cargo.toml"); got != strings.Replace(tomlSource, "0.1.0", "0.2.0", 1) {
		t.Fatalf("toml literals changed: %q", got)
	}

	// Lossy constructs refuse BEFORE any mutation.
	for _, c := range []struct {
		path, expr, code string
	}{
		{"tagged.yaml", `.ref = "other"`, "JQ_EDIT_LOSSY"},
		{"anchored.yaml", ".base.x = 2", "JQ_EDIT_LOSSY"},
		{"commented.toml", ".a.b = 2", "JQ_EDIT_LOSSY"},
	} {
		before := h.disk(c.path)
		h.exec("", "yq", "-i", c.expr, c.path).refused(t, c.path+" "+c.expr, c.code)
		if h.disk(c.path) != before {
			t.Fatalf("%s mutated despite %s refusal", c.path, c.code)
		}
	}

	// Explicit format conversion for nonsecret invocations keeps existing semantics.
	h.exec("", "yq", "-i", "-o", "json", ".port = 9090", "convert.yaml").expect(t, "yq -i -o json", "", 0)
	if got := h.disk("convert.yaml"); !strings.Contains(got, `"port": 9090`) {
		t.Fatalf("explicit -o json conversion = %q", got)
	}
}

// TestYqInPlaceJSONNumberFidelityAndDuplicateKeyRefusal verifies that
// non-binary-exact decimals, exponents, and high-precision decimals survive
// untouched while genuine numeric updates apply, and duplicate JSON object
// members (direct, nested, escape-equivalent) are refused before mutation.
func TestYqInPlaceJSONNumberFidelityAndDuplicateKeyRefusal(t *testing.T) {
	numJSON := "{\"flag\":false,\"tenth\":0.10,\"exp\":1e2,\"small\":1.0e-3,\"precise\":12345678901234567890.123456789,\"count\":5}\n"
	h := newHarness(t, map[string]string{
		"nums.json":       numJSON,
		"dup_direct.json": "{\"a\":1,\"a\":2,\"other\":\"keep\"}\n",
		"dup_nested.json": "{\"nested\":{\"k\":1,\"k\":2},\"other\":\"keep\"}\n",
		"dup_escape.json": "{\"a\":1,\"\\u0061\":2,\"other\":\"keep\"}\n",
	})

	// Unrelated update preserves all untouched numeric literals verbatim.
	h.exec("", "yq", "-i", ".flag = true", "nums.json").expect(t, "yq -i unrelated field", "", 0)
	want := strings.Replace(numJSON, `"flag":false`, `"flag":true`, 1)
	if got := h.disk("nums.json"); got != want {
		t.Fatalf("numeric literals changed:\n got: %q\nwant: %q", got, want)
	}

	// Genuine numeric update applies cleanly while other literals remain verbatim.
	h.exec("", "yq", "-i", ".count = 42", "nums.json").expect(t, "yq -i numeric update", "", 0)
	want2 := strings.Replace(want, `"count":5`, `"count":42`, 1)
	if got := h.disk("nums.json"); got != want2 {
		t.Fatalf("numeric update lost literals:\n got: %q\nwant: %q", got, want2)
	}

	// Duplicate JSON members refuse before any mutation.
	for _, name := range []string{"dup_direct.json", "dup_nested.json", "dup_escape.json"} {
		before := h.disk(name)
		h.exec("", "yq", "-i", `.other = "changed"`, name).refused(t, name, "JQ_EDIT_LOSSY")
		if got := h.disk(name); got != before {
			t.Fatalf("%s mutated despite duplicate-key refusal: %q", name, got)
		}
	}

	// Formatting switches (-P, -I, -N, eval-all) MUST NOT bypass loss checks.
	h2 := newHarness(t, map[string]string{
		"commented.toml": "[a]\n# keep\nb = 1\n",
		"dup.json":       "{\"a\":1,\"a\":2,\"other\":\"keep\"}\n",
		"ordered.json":   "{\"z\":1,\"a\":2}\n",
	})
	for _, argv := range [][]string{
		{"yq", "-i", "-P", ".a.b = 2", "commented.toml"},
		{"yq", "-i", "-I", "4", ".a.b = 2", "commented.toml"},
		{"yq", "-i", "-N", ".a.b = 2", "commented.toml"},
		{"yq", "eval-all", "-i", ".a.b = 2", "commented.toml"},
	} {
		before := h2.disk("commented.toml")
		h2.exec("", argv...).refused(t, strings.Join(argv, " "), "JQ_EDIT_LOSSY")
		if h2.disk("commented.toml") != before {
			t.Fatalf("commented.toml mutated under %v", argv)
		}
	}
	for _, argv := range [][]string{
		{"yq", "-i", "-P", `.other = "x"`, "dup.json"},
		{"yq", "-i", "-I", "4", `.other = "x"`, "dup.json"},
	} {
		before := h2.disk("dup.json")
		h2.exec("", argv...).refused(t, strings.Join(argv, " "), "JQ_EDIT_LOSSY")
		if h2.disk("dup.json") != before {
			t.Fatalf("dup.json mutated under %v", argv)
		}
	}

	// Order-sensitive expressions (keys, to_entries[0]) see exact source key order.
	readFirst := h2.exec("", "yq", "(keys | .[0])", "ordered.json")
	readFirst.expect(t, "read first key", "z\n", 0)
	h2.exec("", "yq", "-i", `.first = (keys | .[0])`, "ordered.json").expect(t, "yq -i order-sensitive keys", "", 0)
	if got := h2.disk("ordered.json"); got != "{\"z\":1,\"a\":2,\"first\":\"z\"}\n" {
		t.Fatalf("order-sensitive yq -i = %q, want first key \"z\"", got)
	}

	// High-precision decimals survive EXACTLY under -I 4 and eval-all.
	h3 := newHarness(t, map[string]string{
		"nums_indent.json": numJSON,
		"nums_ea.json":     numJSON,
		"rows.json":        "{\"rows\":[{\"z\":1,\"a\":2},{\"a\":3,\"z\":4}]}\n",
	})
	h3.exec("", "yq", "-i", "-I", "4", ".flag = true", "nums_indent.json").expect(t, "yq -i -I 4", "", 0)
	gotIndent := h3.disk("nums_indent.json")
	for _, literal := range []string{"0.10", "1e2", "1.0e-3", "12345678901234567890.123456789"} {
		if !strings.Contains(gotIndent, literal) {
			t.Fatalf("-I 4 lost exact literal %q in %q", literal, gotIndent)
		}
	}
	if !strings.Contains(gotIndent, "\n    \"flag\": true") {
		t.Fatalf("-I 4 did not apply 4-space indent: %q", gotIndent)
	}

	h3.exec("", "yq", "eval-all", "-i", ".flag = true", "nums_ea.json").expect(t, "yq eval-all -i", "", 0)
	if got := h3.disk("nums_ea.json"); got != want {
		t.Fatalf("eval-all -i lost exact literals:\n got: %q\nwant: %q", got, want)
	}

	// Per-object key order inside arrays matches ordinary reader and survives write.
	readRow1 := h3.exec("", "yq", "(.rows[1] | keys | .[0])", "rows.json")
	readRow1.expect(t, "read rows[1] first key", "a\n", 0)
	h3.exec("", "yq", "-i", `.picked = (.rows[1] | keys | .[0])`, "rows.json").expect(t, "yq -i rows[1] key order", "", 0)
	wantRows := "{\"rows\":[{\"z\":1,\"a\":2},{\"a\":3,\"z\":4}],\"picked\":\"a\"}\n"
	if got := h3.disk("rows.json"); got != wantRows {
		t.Fatalf("per-object array key order changed:\n got: %q\nwant: %q", got, wantRows)
	}
}
