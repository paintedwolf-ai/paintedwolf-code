package managedwrite_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/managedwrite"
)

// A managed write lands whatever its syntax, and the call states the fault. The
// line it quotes shows the secret as a reference, also where the line is cut.
func TestManagedWriteStatesAFaultWithoutItsSecret(t *testing.T) {
	secret := `qv"7` + strings.Repeat("Hk2mZ9xT4pL8wR3n", 2) + "B6yC1dF5gJ0sV7uK" + strings.Repeat("aE9iO4tXq8Wz5Nc3", 3)
	for sink, write := range map[string]func(*testing.T, *secretRun){
		"sed": func(t *testing.T, run *secretRun) {
			bound, fields := bindCommand(t, "sed", "sed", "-i", `s|"api_key":"placeholder"|"api_key":"`+run.unusual+`"|`, filepath.Base(run.path))
			request, err := managedwrite.ParseSedRequest(bound, fields)
			testutil.FailErr(t, "parse sed", err)
			_, err = managedwrite.Execute(t.Context(), run.deps, run.tc, request)
			testutil.FailErr(t, "run sed", err)
			if got := string(run.disk(t)); got != `{"api_key":"`+secret+"\"}\n" {
				t.Fatalf("the file holds %d bytes, want the line with the value", len(got))
			}
		},
		// yq leaves a sound file, and a later part of the call breaks its line.
		"yq": func(t *testing.T, run *secretRun) {
			run.yq(t, "--arg", "v", run.unusual, ".api_key = $v")
			sound := string(run.disk(t))
			run.tc.WroteText(t.Context(), run.path, syntaxhealth.BeforeText(&sound), strings.Replace(sound, "}", "}}", 1))
		},
	} {
		t.Run(sink, func(t *testing.T) {
			run := newSecretRun(t, "json", secret)
			run.write(t, "{\"api_key\":\"placeholder\"}\n")
			write(t, run)
			run.tc.StateSyntaxFindings(t.Context())
			details, err := json.Marshal(run.out.Facts.FeedbackFor(policycode.SyntaxCheckFindings).Details)
			testutil.FailErr(t, "encode the findings", err)
			exposure.Absent(t, string(details), secret[4:16], secret[36:52], secret[56:68])
			if !strings.Contains(string(details), run.unusual) {
				t.Fatal("the findings do not quote the line with its reference")
			}
		})
	}
}

// A refused yq write names its limit without the value it had resolved.
func TestManagedWriteLimitHidesItsSecret(t *testing.T) {
	env := newManagedWriteTestEnv(t)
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

// TestYamlSingleQuotedAndTomlEscapedRereadRedaction verifies that YAML
// single-quote doubling and TOML double-quote escapes are included in
// secretmatch.EncodedForms for reread redaction.
func TestYamlSingleQuotedAndTomlEscapedRereadRedaction(t *testing.T) {
	yamlSecret := "pw_synth'quote_val"
	forms := secretmatch.EncodedForms(yamlSecret)
	if !slices.Contains(forms, "pw_synth''quote_val") {
		t.Fatalf("EncodedForms missing YAML single-quoted spelling for %q: %q", yamlSecret, forms)
	}
	tomlSecret := `pw_synth"slash\val`
	tomlForms := secretmatch.EncodedForms(tomlSecret)
	if !slices.Contains(tomlForms, `pw_synth\"slash\\val`) {
		t.Fatalf("EncodedForms missing TOML/JSON escaped spelling for %q: %q", tomlSecret, tomlForms)
	}
}

// TestYqParseRejectsQueryMetadataBeforeResolution verifies that module, import,
// and include metadata are rejected at parse time before any secret resolution.
func TestYqParseRejectsQueryMetadataBeforeResolution(t *testing.T) {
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
			if reject == nil || reject.Code != policycode.SecretValueOpaque {
				t.Fatalf("expected SECRET_VALUE_OPAQUE, got %+v", err)
			}
		})
	}
}

func TestWritesReferenceOnlyForStoredForms(t *testing.T) {
	token := secretmatch.ReferenceToken("01960000-0000-7000-8000-000000009913")
	for _, tc := range []struct {
		argv []string
		want bool
	}{
		{[]string{"sed", "-i", "s/^TOKEN=old$/TOKEN=" + token + "/", "app.env"}, true},
		{[]string{"sed", "s/^TOKEN=old$/TOKEN=" + token + "/", "app.env"}, false},
		{[]string{"sed", "-i", "s/^TOKEN=old$/TOKEN=new/", "app.env"}, false},
		{[]string{"yq", "-i", "--arg", "v", token, ".token = $v", "app.yaml"}, true},
	} {
		bound, raw := bindCommand(t, tc.argv[0], tc.argv...)
		if got := managedwrite.WritesReference(bound, raw); got != tc.want {
			t.Errorf("%v writes a reference = %t, want %t", tc.argv, got, tc.want)
		}
	}
}
