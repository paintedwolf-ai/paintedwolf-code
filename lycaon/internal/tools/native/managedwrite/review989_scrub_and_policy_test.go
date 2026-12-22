package managedwrite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textsearch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	nativejq "github.com/lycaon/lycaon/internal/tools/native/jq"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type failingEchoWriter struct {
	errFn func(content string) error
}

func (w failingEchoWriter) Apply(_ context.Context, in native.WriteInput, _ tools.ToolContext) (native.WriteResult, error) {
	return native.WriteResult{}, w.errFn(in.Content)
}

type noopPinRecorder struct{}

func (noopPinRecorder) AppendRevisionPin(context.Context, string, toolcontract.ExecutionRevision) error {
	return nil
}

type staticFileResolver struct {
	secrets map[string]string
	calls   int
}

func (r *staticFileResolver) ResolveForFileWrite(ctx context.Context, _ tools.ToolContext, req ResolveRequest) (*secretcap.Resolution, error) {
	r.calls++
	args := make(map[string]any, len(req.Operands))
	for i, op := range req.Operands {
		args[fmt.Sprintf("op_%d", i)] = secretmatch.ReferenceToken(op.ID)
	}
	return secretcap.Resolve(ctx, args, func(_ context.Context, id string) (secretcap.ResolvedSecret, error) {
		val, ok := r.secrets[id]
		if !ok {
			return secretcap.ResolvedSecret{}, errors.New("unknown synthetic secret")
		}
		return secretcap.ResolvedSecret{Value: val, Name: "synthetic_rotation"}, nil
	}, secretcap.ResolveContext{ToolName: req.Command})
}

// TestReview989ManagedWriteScrubsDiagnosticsAcrossBothSinks verifies Item 6:
// when synthetic secret rotation triggers publication/validation failures across
// both yq and sed sinks, Execute scrubs the returned error (including nested
// ToolReject.Data snippets and wrapped error text) while the owning resolution
// is still alive, before withholding/finishing.
func TestReview989ManagedWriteScrubsDiagnosticsAcrossBothSinks(t *testing.T) {
	const (
		newID     = "01960000-0000-7000-8000-000000009911"
		newSecret = "pw_synth_rot_989_val"
	)
	token := secretmatch.ReferenceToken(newID)
	dir := t.TempDir()

	yamlFile := filepath.Join(dir, "config.yaml")
	envFile := filepath.Join(dir, ".env")
	testutil.FailErr(t, "seed yaml", os.WriteFile(yamlFile, []byte("api_key: old_placeholder\n"), 0o644))
	testutil.FailErr(t, "seed env", os.WriteFile(envFile, []byte("API_KEY=old_placeholder\n"), 0o644))

	cases := []struct {
		name string
		req  *Request
	}{
		{
			name: "yq publication failure echoing secret in reject data and wrapper",
			req: &Request{
				Kind:    KindScalarAssign,
				Command: "yq",
				Target:  "config.yaml",
				ScalarAssign: &ScalarAssignment{
					Query:    ".api_key = $new",
					Path:     []nativejq.ScalarPathStep{{Key: "api_key"}},
					NewRefID: newID,
				},
			},
		},
		{
			name: "sed publication failure echoing secret in reject data and wrapper",
			req: &Request{
				Kind:    KindGuardedLineReplace,
				Command: "sed",
				Target:  ".env",
				GuardedLine: &GuardedLineReplace{
					Pattern:     "^API_KEY=.*$",
					Extended:    true,
					Replacement: []ReplacementPiece{{Kind: PieceLiteral, Literal: []byte("API_KEY=")}, {Kind: PieceSecretRef, SecretID: newID}},
				},
			},
		},
	}

	for _, tcCase := range cases {
		t.Run(tcCase.name, func(t *testing.T) {
			resolver := &staticFileResolver{secrets: map[string]string{newID: newSecret}}
			regexEngine, err := textsearch.NewPOSIXEngine()
			testutil.FailErr(t, "posix engine", err)
			tctx := tools.ToolContext{}
			tctx.Source.WorkspaceRoot = dir
			paths, err := projectpaths.NewProgramPaths(context.Background(), nil, tctx, "")
			testutil.FailErr(t, "program paths", err)
			deps := ExecuteDeps{
				Revisions: native.ExecutionRevisions{},
				Pins:      noopPinRecorder{},
				Paths:     paths,
				Write: failingEchoWriter{
					errFn: func(content string) error {
						reject := &toolrejection.ToolReject{
							Code: "SYNTAX_HEALTH_REFUSED",
							Data: map[string]any{
								"snippet": content,
								"details": []map[string]any{{"line": content}},
							},
						}
						return fmt.Errorf("validation failed on %s: %w", strings.TrimSpace(content), reject)
					},
				},
				Resolver: resolver,
				Regex:    regexEngine,
			}

			_, err = Execute(context.Background(), tctx, deps, tcCase.req)
			if err == nil {
				t.Fatal("expected publication failure")
			}
			if resolver.calls != 1 {
				t.Fatalf("expected 1 resolver call, got %d", resolver.calls)
			}
			if strings.Contains(err.Error(), newSecret) {
				t.Fatalf("raw secret leaked in error text: %q", err.Error())
			}
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != "SYNTAX_HEALTH_REFUSED" {
				t.Fatalf("expected preserved ToolReject code SYNTAX_HEALTH_REFUSED, got %+v", reject)
			}
			rawData, mErr := json.Marshal(reject.Data)
			testutil.FailErr(t, "marshal scrubbed reject data", mErr)
			if strings.Contains(string(rawData), newSecret) {
				t.Fatalf("raw secret leaked in ToolReject.Data: %s", string(rawData))
			}
			if !strings.Contains(string(rawData), token) {
				t.Fatalf("expected scrubbed reference token in ToolReject.Data, got %s", string(rawData))
			}
		})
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
			argv := []string{"yq", "-i", "--arg", "new", token, expr, "config.yaml"}
			req, matched, err := ParseYq(argv)
			if !matched {
				t.Fatalf("expected ParseYq to recognize secret-bearing yq invocation")
			}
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
	sedReq := &Request{Kind: KindGuardedLineReplace, Command: "sed"}
	sedLegacy, ok := sedReq.LegacyDeniedTools()
	if !ok {
		t.Fatal("expected sed Request to be supported")
	}
	if !slices.Equal(sedLegacy, []string{"write", "edit", "replace_lines"}) {
		t.Fatalf("sed LegacyDeniedTools = %v, want [write edit replace_lines]", sedLegacy)
	}

	yqReq := &Request{Kind: KindScalarAssign, Command: "yq"}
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
