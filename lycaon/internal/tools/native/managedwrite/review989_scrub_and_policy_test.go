package managedwrite_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/managedwrite"
)

// TestReview989ManagedWriteScrubsDiagnosticsAcrossBothSinks verifies Item 6:
// when synthetic secret rotation triggers publication/validation failures across
// both sed and yq sinks, Execute scrubs the returned error while the owning
// resolution is still alive, before withholding/finishing.
func TestReview989ManagedWriteScrubsDiagnosticsAcrossBothSinks(t *testing.T) {
	env := newManagedWriteTestEnv(t)

	// 1. sed sink writing an unescaped quote-bearing secret into a JSON file
	// triggers a real WriteTool syntax-health refusal whose diagnostics/snippets
	// must never leak the raw secret value.
	jsonPath := filepath.Join(env.root, "broken.json")
	testutil.FailErr(t, "seed broken.json", os.WriteFile(jsonPath, []byte("{\"api_key\":\"placeholder\"}\n"), 0o600))
	sedBound, sedFields := bindCommand(t, "sed", "sed", "-i", `s|"api_key":"placeholder"|"api_key":"`+env.newRef+`"|`, "broken.json")
	sedReq, err := managedwrite.ParseSedRequest(sedBound, sedFields)
	testutil.FailErr(t, "parse sed request", err)
	_, err = managedwrite.Execute(context.Background(), env.deps, env.tc, sedReq)
	if err == nil {
		t.Fatal("expected syntax-health refusal on sed writing quote-bearing secret into JSON")
	}
	if strings.Contains(err.Error(), env.newSecret) {
		t.Fatalf("sed failure leaked raw secret in error text: %q", err.Error())
	}
	if reject := toolrejection.AsToolReject(err); reject != nil {
		rawData, mErr := json.Marshal(reject.Data)
		testutil.FailErr(t, "marshal sed reject data", mErr)
		if strings.Contains(string(rawData), env.newSecret) {
			t.Fatalf("sed failure leaked raw secret in ToolReject.Data: %s", string(rawData))
		}
	}

	// 2. yq sink triggering a post-resolution MaxFileBytes failure scrubs any
	// diagnostic without leaking the raw secret value.
	yamlPath := filepath.Join(env.root, "tiny.yaml")
	testutil.FailErr(t, "seed tiny.yaml", os.WriteFile(yamlPath, []byte("api_key: a\n"), 0o600))
	tinyDeps := env.deps
	tinyDeps.MaxFileBytes = 12
	yqBound, yqFields := bindCommand(t, "yq", "yq", "-i", "--arg", "v", env.newRef, ".api_key = $v", "tiny.yaml")
	yqReq, err := managedwrite.ParseYqRequest(yqBound, yqFields)
	testutil.FailErr(t, "parse yq request", err)
	_, err = managedwrite.Execute(context.Background(), tinyDeps, env.tc, yqReq)
	if err == nil {
		t.Fatal("expected MaxFileBytes refusal on yq")
	}
	if strings.Contains(err.Error(), env.newSecret) {
		t.Fatalf("yq failure leaked raw secret in error text: %q", err.Error())
	}
	if reject := toolrejection.AsToolReject(err); reject != nil {
		rawData, mErr := json.Marshal(reject.Data)
		testutil.FailErr(t, "marshal yq reject data", mErr)
		if strings.Contains(string(rawData), env.newSecret) {
			t.Fatalf("yq failure leaked raw secret in ToolReject.Data: %s", string(rawData))
		}
	}
}

// TestReview989YamlSingleQuotedAndTomlEscapedRereadRedaction verifies Item 6
// success rereads through YAML single-quote doubling and TOML double-quote escapes.
func TestReview989YamlSingleQuotedAndTomlEscapedRereadRedaction(t *testing.T) {
	yamlSecret := "pw_synth'quote_989"
	forms := secretmatch.EncodedForms(yamlSecret)
	if !slices.Contains(forms, "pw_synth''quote_989") {
		t.Fatalf("EncodedForms missing YAML single-quoted spelling for %q: %q", yamlSecret, forms)
	}
	tomlSecret := `pw_synth"slash\989`
	tomlForms := secretmatch.EncodedForms(tomlSecret)
	if !slices.Contains(tomlForms, `pw_synth\"slash\\989`) {
		t.Fatalf("EncodedForms missing TOML/JSON escaped spelling for %q: %q", tomlSecret, tomlForms)
	}
}

// TestReview989YqParseRejectsQueryMetadataBeforeResolution verifies Item 8:
// module, import, and include metadata are rejected at parse time before any
// secret resolution occurs.
func TestReview989YqParseRejectsQueryMetadataBeforeResolution(t *testing.T) {
	const newID = "01960000-0000-7000-8000-000000009912"
	token := secretmatch.ReferenceToken(newID)
	for _, expr := range []string{
		`module {"meta": 1}; .api_key = $new`,
		`import "other" as o; .api_key = $new`,
		`include "other"; .api_key = $new`,
	} {
		t.Run(expr, func(t *testing.T) {
			bound, raw := bindCommand(t, "yq", "yq", "-i", "--arg", "new", token, expr, "config.yaml")
			req, err := managedwrite.ParseYqRequest(bound, raw)
			if err == nil || req != nil {
				t.Fatalf("expected rejection for unsupported query metadata %q, got req=%+v err=%v", expr, req, err)
			}
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != "SECRET_REFERENCE_OUTSIDE_SINK" {
				t.Fatalf("expected SECRET_REFERENCE_OUTSIDE_SINK, got %+v", err)
			}
		})
	}
}

// TestReview989SedLegacyDenialsIncludeReplaceLines verifies Item 9:
// sed guarded-line secret writes honor replace_lines alongside write and edit,
// while yq structured writes honor write and jq_edit without blanket denials.
func TestReview989SedLegacyDenialsIncludeReplaceLines(t *testing.T) {
	sedReq := &managedwrite.Request{Kind: managedwrite.KindGuardedLineReplace, Command: "sed"}
	sedLegacy, ok := sedReq.LegacyDeniedTools()
	if !ok {
		t.Fatal("expected sed Request to be supported")
	}
	if !slices.Equal(sedLegacy, []string{"write", "edit", "replace_lines"}) {
		t.Fatalf("sed LegacyDeniedTools = %v, want [write edit replace_lines]", sedLegacy)
	}

	yqReq := &managedwrite.Request{Kind: managedwrite.KindScalarAssign, Command: "yq"}
	yqLegacy, ok := yqReq.LegacyDeniedTools()
	if !ok {
		t.Fatal("expected yq Request to be supported")
	}
	if !slices.Equal(yqLegacy, []string{"write", "jq_edit"}) {
		t.Fatalf("yq LegacyDeniedTools = %v, want [write jq_edit]", yqLegacy)
	}
	if slices.Contains(yqLegacy, "replace_lines") || slices.Contains(yqLegacy, "edit") {
		t.Fatalf("yq LegacyDeniedTools must not blanket-deny line-edit tools: %v", yqLegacy)
	}
}
