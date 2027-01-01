package managedwrite_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testsecret"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	"github.com/lycaon/lycaon/internal/textsearch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/native/managedwrite"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type stubPins struct {
	pins []toolcontract.ExecutionRevision
}

func (p *stubPins) AppendRevisionPin(_ context.Context, _ string, pin toolcontract.ExecutionRevision) error {
	p.pins = append(p.pins, pin)
	return nil
}

func bindCommand(t *testing.T, name string, words ...string) (commandprogram.BoundArgv, commandprogram.Fields) {
	t.Helper()
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "load catalog", err)
	var spec toolcontract.CommandSpecification
	found := false
	for _, c := range catalog.Commands {
		if c.Name == name {
			spec = c
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("command %q not in catalog", name)
	}
	fields := make(commandprogram.Fields, len(words))
	for i, w := range words {
		fields[i] = commandprogram.Field{Value: w}
	}
	bound, err := (commandprogram.CatalogBinder{}).Bind(spec, fields)
	testutil.FailErr(t, "bind "+name, err)
	return bound, fields
}

func TestSedSecretSinkParserRejectsDisallowedForms(t *testing.T) {
	const oldRef = "{{paintedwolf-secret:11111111-1111-4111-8111-111111111111}}"
	const newRef = "{{paintedwolf-secret:22222222-2222-4222-8222-222222222222}}"
	const malformedRef = "{{paintedwolf-secret:not-a-uuid}}"

	cases := []struct {
		name string
		argv []string
		code string
	}{
		{"missing_in_place", []string{"sed", "s/^K=old$/K=" + newRef + "/", ".env"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"backup_suffix_attached", []string{"sed", "-i.bak", "s/^K=old$/K=" + newRef + "/", ".env"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"backup_suffix_separate", []string{"sed", "-i", ".bak", "s/^K=old$/K=" + newRef + "/", ".env"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"quiet_flag", []string{"sed", "-n", "-i", "s/^K=old$/K=" + newRef + "/", ".env"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"print_flag", []string{"sed", "-i", "s/^K=old$/K=" + newRef + "/p", ".env"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"write_flag", []string{"sed", "-i", "s/^K=old$/K=" + newRef + "/w leak.txt", ".env"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"execute_flag", []string{"sed", "-i", "s/^K=old$/K=" + newRef + "/e", ".env"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"multiline_flag", []string{"sed", "-i", "s/^K=old$/K=" + newRef + "/M", ".env"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"extra_command", []string{"sed", "-i", "s/^K=old$/K=" + newRef + "/; p", ".env"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"multiple_e", []string{"sed", "-i", "-e", "s/^K=old$/K=" + newRef + "/", "-e", "p", ".env"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"script_file", []string{"sed", "-i", "-f", newRef, ".env"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"multiple_targets", []string{"sed", "-i", "s/^K=old$/K=" + newRef + "/", "a.env", "b.env"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"stdin_target", []string{"sed", "-i", "s/^K=old$/K=" + newRef + "/", "-"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"ref_in_path", []string{"sed", "-i", "s/a/b/", newRef}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"unanchored_old_ref", []string{"sed", "-i", "s/K=" + oldRef + "/K=" + newRef + "/", ".env"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"regex_wildcard_with_old_ref", []string{"sed", "-i", "s/^.*" + oldRef + ".*$/K=" + newRef + "/", ".env"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"two_old_refs_in_pattern", []string{"sed", "-i", "s/^" + oldRef + ":" + oldRef + "$/" + newRef + "/", ".env"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"fold_on_guarded_rotation", []string{"sed", "-i", "s/^K=" + oldRef + "$/K=" + newRef + "/I", ".env"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"backref_on_guarded_rotation", []string{"sed", "-i", "s/^K=" + oldRef + "$/&" + newRef + "/", ".env"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"case_escape_in_replacement", []string{"sed", "-i", "s/^K=old$/K=\\U" + newRef + "/", ".env"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"malformed_ref", []string{"sed", "-i", "s/^K=old$/K=" + malformedRef + "/", ".env"}, "SECRET_REFERENCE_MALFORMED"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bound, fields := bindCommand(t, "sed", tc.argv...)
			req, err := managedwrite.ParseSedRequest(bound, fields)
			if err == nil || req != nil {
				t.Fatalf("expected rejection for %v, got req=%+v err=%v", tc.argv, req, err)
			}
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code.String() != tc.code {
				t.Fatalf("code = %v, want %s (err=%v)", reject, tc.code, err)
			}
			if !reject.NoFallback {
				t.Fatalf("expected NoFallback=true on %s", tc.code)
			}
		})
	}
}

func TestYqSecretSinkParserRejectsDisallowedForms(t *testing.T) {
	const oldRef = "{{paintedwolf-secret:11111111-1111-4111-8111-111111111111}}"
	const newRef = "{{paintedwolf-secret:22222222-2222-4222-8222-222222222222}}"
	const malformedRef = "{{paintedwolf-secret:broken}}"

	cases := []struct {
		name string
		argv []string
		code string
	}{
		{"missing_in_place", []string{"yq", "--arg", "v", newRef, ".a = $v", "cfg.yaml"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"secret_in_expression", []string{"yq", "-i", `.a = "` + newRef + `"`, "cfg.yaml"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"secret_in_path", []string{"yq", "-i", "--arg", "v", newRef, ".a = $v", newRef}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"computed_path_var", []string{"yq", "-i", "--arg", "v", newRef, ".[$v] = $v", "cfg.yaml"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"computed_path_expr", []string{"yq", "-i", "--arg", "v", newRef, ".[0+1] = $v", "cfg.yaml"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"string_interpolation", []string{"yq", "-i", "--arg", "v", newRef, `.a = "prefix-\($v)"`, "cfg.yaml"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"concat_expression", []string{"yq", "-i", "--arg", "v", newRef, `.a = ($v + "x")`, "cfg.yaml"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"user_function", []string{"yq", "-i", "--arg", "v", newRef, "def f: .; .a = $v", "cfg.yaml"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"diagnostic_debug", []string{"yq", "-i", "--arg", "v", newRef, "debug | .a = $v", "cfg.yaml"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"extra_input_files", []string{"yq", "-i", "--arg", "v", newRef, ".a = $v", "a.yaml", "b.yaml"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"eval_all", []string{"yq", "eval-all", "-i", "--arg", "v", newRef, ".a = $v", "cfg.yaml"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"format_conversion", []string{"yq", "-i", "-o", "json", "--arg", "v", newRef, ".a = $v", "cfg.yaml"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"argjson", []string{"yq", "-i", "--argjson", "v", newRef, ".a = $v", "cfg.yaml"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"mismatched_guard_path", []string{"yq", "-i", "--arg", "old", oldRef, "--arg", "v", newRef, "select(.a == $old) | .b = $v", "cfg.yaml"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"same_var_guard_and_new", []string{"yq", "-i", "--arg", "v", newRef, "select(.a == $v) | .a = $v", "cfg.yaml"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"arbitrary_filter", []string{"yq", "-i", "--arg", "v", newRef, `select(.env == "prod") | .a = $v`, "cfg.yaml"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"unused_extra_secret_arg", []string{"yq", "-i", "--arg", "old", oldRef, "--arg", "v", newRef, ".a = $v", "cfg.yaml"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"mixed_arg_value", []string{"yq", "-i", "--arg", "v", "prefix-" + newRef, ".a = $v", "cfg.yaml"}, "SECRET_REFERENCE_OUTSIDE_SINK"},
		{"malformed_ref", []string{"yq", "-i", "--arg", "v", malformedRef, ".a = $v", "cfg.yaml"}, "SECRET_REFERENCE_MALFORMED"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bound, fields := bindCommand(t, "yq", tc.argv...)
			req, err := managedwrite.ParseYqRequest(bound, fields)
			if err == nil || req != nil {
				t.Fatalf("expected rejection for %v, got req=%+v err=%v", tc.argv, req, err)
			}
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code.String() != tc.code {
				t.Fatalf("code = %v, want %s (err=%v)", reject, tc.code, err)
			}
			if !reject.NoFallback {
				t.Fatalf("expected NoFallback=true on %s", tc.code)
			}
		})
	}
}

type managedWriteTestEnv struct {
	root         string
	tc           tools.ToolContext
	deps         managedwrite.ExecuteDeps
	resolveCalls *atomic.Int64
	oldSecret    string
	newSecret    string
	multiLine    string
	oldRef       string
	newRef       string
	multiRef     string
}

func newManagedWriteTestEnv(t *testing.T) *managedWriteTestEnv {
	t.Helper()
	env := &managedWriteTestEnv{
		root:         t.TempDir(),
		resolveCalls: &atomic.Int64{},
		oldSecret:    `old^$.*+?[](){}|\&/"'🔐`,
		newSecret:    `new/\|&"'$1\U🔐日本語`,
		multiLine:    "-----BEGIN SYNTHETIC-----\nline-one-abc\nline-two-xyz\n-----END SYNTHETIC-----",
	}
	boundary := nativefixture.Boundary(t)
	env.tc = nativefixture.Context(env.root)
	env.tc.Identity.ProjectID = "proj-1"
	env.tc.Identity.SessionID = "sess-1"
	env.tc.Identity.ParentSessionID = "root-1"
	env.tc.Identity.ToolCallID = "call-1"

	secFixture := testsecret.New(t, "proj-1", "root-1", "sess-1")
	env.oldRef = secFixture.Put(t, "old key", env.oldSecret, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	env.newRef = secFixture.Put(t, "new key", env.newSecret, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	env.multiRef = secFixture.Put(t, "multiline pem", env.multiLine, secretcap.ScopeChat, secretcap.OriginGenerated).Reference

	resolver := managedwrite.ResolverFunc(func(ctx context.Context, tc tools.ToolContext, req managedwrite.ResolveRequest) (*secretcap.Resolution, error) {
		env.resolveCalls.Add(1)
		args := map[string]any{}
		for i, op := range req.Operands {
			args[string(op.Role)+"_"+string(rune('0'+i))] = secretmatch.ReferenceToken(op.ID)
		}
		res, err := secFixture.Service.Resolve(ctx, args, secretcap.ResolveContext{
			ProjectID:     tc.Identity.ProjectID,
			ChatSessionID: tc.ChatSessionID(),
			SessionID:     tc.Identity.SessionID,
			ToolName:      req.Command,
			ToolCallID:    tc.Identity.ToolCallID,
		})
		if err != nil {
			return nil, err
		}
		if req.LineOriented && res.HasUnsafeFileBytes() {
			res.Withhold(ctx)
			res.Finish(ctx)
			return nil, &toolrejection.ToolReject{Code: policycode.SecretReferenceValueUnsafe}
		}
		return res, nil
	})

	regexEngine, err := textsearch.NewPOSIXEngine()
	testutil.FailErr(t, "posix engine", err)
	writeTool := &native.WriteTool{Boundary: boundary}
	paths, err := projectpaths.NewProgramPaths(t.Context(), boundary, env.tc, "")
	testutil.FailErr(t, "program paths", err)
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "memory limits", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "program memory", err)
	env.deps = managedwrite.ExecuteDeps{
		Memory:       memory,
		Revisions:    native.ExecutionRevisions{Boundary: boundary},
		Pins:         &stubPins{},
		Write:        writeTool,
		Paths:        paths,
		MaxFileBytes: 1 << 20,
		ExecutionID:  "exec-1",
		Regex:        regexEngine,
		Resolver:     resolver,
	}
	return env
}

func TestManagedWriteExecuteSedGuardedRotationAndInvariants(t *testing.T) {
	env := newManagedWriteTestEnv(t)

	// 1. Sed guarded rotation with punctuation, regex metacharacters, Unicode, and no final newline.
	envPath := filepath.Join(env.root, "dir with spaces", ".env")
	testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(envPath), 0o755))
	envBefore := "HOST=localhost\nAPI_KEY=" + env.oldSecret + "\nPORT=5432"
	testutil.FailErr(t, "write .env", os.WriteFile(envPath, []byte(envBefore), 0o600))

	bound, fields := bindCommand(t, "sed", "sed", "-i", "s|^API_KEY="+env.oldRef+"$|API_KEY="+env.newRef+"|", "dir with spaces/.env")
	req, err := managedwrite.ParseSedRequest(bound, fields)
	testutil.FailErr(t, "parse sed rotation", err)
	res, err := managedwrite.Execute(t.Context(), env.deps, env.tc, req)
	testutil.FailErr(t, "execute sed rotation", err)
	if !res.Published {
		t.Fatal("expected sed rotation to publish")
	}
	gotEnv, err := os.ReadFile(envPath)
	testutil.FailErr(t, "read .env", err)
	wantEnv := "HOST=localhost\nAPI_KEY=" + env.newSecret + "\nPORT=5432"
	if string(gotEnv) != wantEnv {
		t.Fatalf(".env mismatch (len=%d want=%d)", len(gotEnv), len(wantEnv))
	}

	// 2. Sed rejects NUL/newline in resolved secret with SECRET_REFERENCE_VALUE_UNSAFE and no mutation.
	bound, fields = bindCommand(t, "sed", "sed", "-i", "s|^API_KEY="+env.newRef+"$|API_KEY="+env.multiRef+"|", "dir with spaces/.env")
	req, err = managedwrite.ParseSedRequest(bound, fields)
	testutil.FailErr(t, "parse sed multiline", err)
	_, err = managedwrite.Execute(t.Context(), env.deps, env.tc, req)
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.SecretReferenceValueUnsafe {
		t.Fatalf("sed multiline err = %v, want SECRET_REFERENCE_VALUE_UNSAFE", err)
	}
	exposure.Absent(t, err.Error(), env.multiLine)

	// 3. Sed rejects ambiguous multiple matches without leaking secret bytes.
	dupPath := filepath.Join(env.root, "dup.env")
	testutil.FailErr(t, "write dup.env", os.WriteFile(dupPath, []byte("API_KEY="+env.oldSecret+"\nAPI_KEY="+env.oldSecret+"\n"), 0o600))
	bound, fields = bindCommand(t, "sed", "sed", "-i", "s|^API_KEY="+env.oldRef+"$|API_KEY="+env.newRef+"|", "dup.env")
	req, err = managedwrite.ParseSedRequest(bound, fields)
	testutil.FailErr(t, "parse sed dup", err)
	_, err = managedwrite.Execute(t.Context(), env.deps, env.tc, req)
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.EditOldStringAmbiguous {
		t.Fatalf("sed ambiguous err = %v, want EDIT_OLD_STRING_AMBIGUOUS", err)
	}
	exposure.Absent(t, err.Error(), env.oldSecret)
	exposure.Absent(t, err.Error(), env.newSecret)
}

func TestManagedWriteExecuteYqGuardedRotationAndInvariants(t *testing.T) {
	env := newManagedWriteTestEnv(t)

	// YAML guarded rotation including multiline values and comment preservation.
	yamlPath := filepath.Join(env.root, "config.yaml")
	yamlBefore := "# database config\ndatabase:\n  host: localhost\n  password: " + `"` + strings.ReplaceAll(strings.ReplaceAll(env.oldSecret, `\`, `\\`), `"`, `\"`) + `"` + " # secret\n"
	testutil.FailErr(t, "write config.yaml", os.WriteFile(yamlPath, []byte(yamlBefore), 0o600))

	bound, fields := bindCommand(t, "yq", "yq", "-i", "--arg", "old", env.oldRef, "--arg", "v", env.multiRef, "select(.database.password == $old) | .database.password = $v", "config.yaml")
	req, err := managedwrite.ParseYqRequest(bound, fields)
	testutil.FailErr(t, "parse yq rotation", err)
	res, err := managedwrite.Execute(t.Context(), env.deps, env.tc, req)
	testutil.FailErr(t, "execute yq yaml rotation", err)
	if !res.Published {
		t.Fatal("expected yq yaml rotation to publish")
	}
	gotYAML, err := os.ReadFile(yamlPath)
	testutil.FailErr(t, "read config.yaml", err)
	if !strings.Contains(string(gotYAML), "# database config") || !strings.Contains(string(gotYAML), "BEGIN SYNTHETIC") {
		t.Fatalf("config.yaml lost comment or multiline value (len=%d)", len(gotYAML))
	}

	// JSON multiline + compact layout preservation.
	jsonPath := filepath.Join(env.root, "config.json")
	testutil.FailErr(t, "write config.json", os.WriteFile(jsonPath, []byte(`{"n":1.50,"secret":"placeholder"}`+"\n"), 0o600))
	bound, fields = bindCommand(t, "yq", "yq", "-i", "--arg", "v", env.multiRef, ".secret = $v", "config.json")
	req, err = managedwrite.ParseYqRequest(bound, fields)
	testutil.FailErr(t, "parse yq json", err)
	res, err = managedwrite.Execute(t.Context(), env.deps, env.tc, req)
	testutil.FailErr(t, "execute yq json", err)
	if !res.Published {
		t.Fatal("expected yq json write to publish")
	}
	gotJSON, err := os.ReadFile(jsonPath)
	testutil.FailErr(t, "read config.json", err)
	if !strings.Contains(string(gotJSON), `"n":1.50`) || !strings.Contains(string(gotJSON), `\nline-one-abc\n`) {
		t.Fatalf("config.json did not preserve layout or multiline value (len=%d)", len(gotJSON))
	}

	// TOML assignment, and a refused document that resolves no secret.
	tomlPath := filepath.Join(env.root, "config.toml")
	testutil.FailErr(t, "write config.toml", os.WriteFile(tomlPath, []byte("[db]\npassword = \"old\"\n"), 0o600))
	bound, fields = bindCommand(t, "yq", "yq", "-i", "--arg", "v", env.multiRef, ".db.password = $v", "config.toml")
	req, err = managedwrite.ParseYqRequest(bound, fields)
	testutil.FailErr(t, "parse yq toml", err)
	res, err = managedwrite.Execute(t.Context(), env.deps, env.tc, req)
	testutil.FailErr(t, "execute yq toml", err)
	if !res.Published {
		t.Fatal("expected yq toml write to publish")
	}
	gotTOML, err := os.ReadFile(tomlPath)
	testutil.FailErr(t, "read config.toml", err)
	if !strings.Contains(string(gotTOML), `\nline-one-abc\n`) {
		t.Fatalf("config.toml missing multiline value (len=%d)", len(gotTOML))
	}

	twice := filepath.Join(env.root, "twice.yaml")
	testutil.FailErr(t, "write twice.yaml", os.WriteFile(twice, []byte("db:\n  password: old\n  password: older\n"), 0o600))
	callsBefore := env.resolveCalls.Load()
	bound, fields = bindCommand(t, "yq", "yq", "-i", "--arg", "v", env.newRef, ".db.password = $v", "twice.yaml")
	req, err = managedwrite.ParseYqRequest(bound, fields)
	testutil.FailErr(t, "parse twice.yaml", err)
	_, err = managedwrite.Execute(t.Context(), env.deps, env.tc, req)
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.JqEditLossy {
		t.Fatalf("twice.yaml err = %v, want JQ_EDIT_LOSSY", err)
	}
	if env.resolveCalls.Load() != callsBefore {
		t.Fatalf("twice.yaml triggered %d secret resolution(s), want 0", env.resolveCalls.Load()-callsBefore)
	}

	// Multi-document YAML refuses BEFORE secret resolution.
	multiDocYAML := filepath.Join(env.root, "multi.yaml")
	testutil.FailErr(t, "write multi.yaml", os.WriteFile(multiDocYAML, []byte("a: 1\n---\na: 2\n"), 0o600))
	callsBefore = env.resolveCalls.Load()
	bound, fields = bindCommand(t, "yq", "yq", "-i", "--arg", "v", env.newRef, ".a = $v", "multi.yaml")
	req, err = managedwrite.ParseYqRequest(bound, fields)
	testutil.FailErr(t, "parse multi.yaml", err)
	_, err = managedwrite.Execute(t.Context(), env.deps, env.tc, req)
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.JqEditResultCount {
		t.Fatalf("multi.yaml err = %v, want JQ_EDIT_RESULT_COUNT", err)
	}
	if env.resolveCalls.Load() != callsBefore {
		t.Fatalf("multi.yaml triggered %d secret resolution(s), want 0", env.resolveCalls.Load()-callsBefore)
	}
}

var _ = sandbox.Boundary{}

func TestLegacyDeniedToolsAndUnsupportedVariantFailClosed(t *testing.T) {
	t.Parallel()

	if got, ok := (&managedwrite.Request{Kind: managedwrite.KindGuardedLineReplace, Command: "sed"}).LegacyDeniedTools(); !ok || len(got) != 3 || got[0] != "write" || got[1] != "edit" || got[2] != "replace_lines" {
		t.Fatalf("sed guarded line replace = (%v, %v), want ([write edit replace_lines], true)", got, ok)
	}
	if got, ok := (&managedwrite.Request{Kind: managedwrite.KindScalarAssign, Command: "yq"}).LegacyDeniedTools(); !ok || len(got) != 2 || got[0] != "write" || got[1] != "jq_edit" {
		t.Fatalf("yq scalar assign = (%v, %v), want ([write jq_edit], true)", got, ok)
	}
	for _, bad := range []*managedwrite.Request{
		nil,
		{Kind: managedwrite.KindGuardedLineReplace, Command: "yq"},
		{Kind: managedwrite.KindScalarAssign, Command: "sed"},
		{Kind: managedwrite.KindGuardedLineReplace, Command: "awk"},
		{Kind: "unknown_kind", Command: "sed"},
	} {
		if got, ok := bad.LegacyDeniedTools(); ok || len(got) != 0 {
			t.Fatalf("unsupported request %+v: LegacyDeniedTools = (%v, %v), want (nil, false)", bad, got, ok)
		}
		if bad != nil {
			if req := bad.ToToolRequest(); req != nil {
				t.Fatalf("unsupported request %+v produced ToToolRequest %+v, want nil", bad, req)
			}
			if _, err := managedwrite.Execute(t.Context(), managedwrite.ExecuteDeps{}, tools.ToolContext{}, bad); err == nil {
				t.Fatalf("unsupported request %+v succeeded Execute, want fail-closed error", bad)
			}
		}
	}
}

// A line address picks for a secret the lines that sed picks: a range that ends
// before it starts is its first line.
func TestSedLineAddressesMeanTheSameForSecrets(t *testing.T) {
	env := newManagedWriteTestEnv(t)
	path := filepath.Join(env.root, "lines.env")
	for address, chosen := range map[string]string{
		"": "123", "1": "1", "2": "2", "$": "3", "2,$": "23", "1,2": "12", "3,1": "3", "9": "", "2,9": "23",
		"1!": "23", "$!": "12", "2,$!": "1", "3,1!": "12", "1,3!": "",
	} {
		for guarded := 1; guarded <= 3; guarded++ {
			lines := []string{"A=1", "B=2", "C=3"}
			lines[guarded-1] = "KEY=marker"
			want := strings.Join(lines, "\n") + "\n"
			testutil.FailErr(t, "write lines", os.WriteFile(path, []byte(strings.Replace(want, "marker", env.oldSecret, 1)), 0o600))

			bound, fields := bindCommand(t, "sed", "sed", "-i", address+"s|^KEY="+env.oldRef+"$|KEY="+env.newRef+"|", "lines.env")
			request, err := managedwrite.ParseSedRequest(bound, fields)
			testutil.FailErr(t, "parse address "+address, err)
			result, err := managedwrite.Execute(t.Context(), env.deps, env.tc, request)
			selected := strings.Contains(chosen, strconv.Itoa(guarded))
			if result.Published != selected || (err == nil) != selected {
				t.Errorf("address %q with the key at line %d: published %t, refused %t, want published %t", address, guarded, result.Published, err != nil, selected)
			}
			secret := env.oldSecret
			if selected {
				secret = env.newSecret
			}
			got, err := os.ReadFile(path)
			testutil.FailErr(t, "read lines", err)
			if string(got) != strings.Replace(want, "marker", secret, 1) {
				t.Errorf("address %q with the key at line %d wrote other bytes", address, guarded)
			}
		}
	}
}

type lastRead struct{ content string }

func (r lastRead) LastDeliveredSource(context.Context, string, string, string) (toolcontract.SourcePin, bool, error) {
	digest := sourceview.NewTextDigest()
	_, _ = digest.Write([]byte(r.content))
	return toolcontract.SourcePin{SHA256: digest.Sum(), Representation: toolcontract.OriginalEncodedBytes}, r.content != "", nil
}

// A refused search for a line says whether the file changed since the session
// read it, for a public pattern and for one with a secret.
func TestARefusedSecretEditSaysWhetherTheFileChanged(t *testing.T) {
	env := newManagedWriteTestEnv(t)
	const text = "HOST=localhost\n"
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(env.root, "app.env"), []byte(text), 0o600))
	for _, pattern := range []string{"^API_KEY=.*$", "^API_KEY=" + env.oldRef + "$"} {
		for read, want := range map[string]string{"": "read_not_recorded", text: "unchanged_since_read", "API_KEY=x\n": "changed_since_read"} {
			bound, fields := bindCommand(t, "sed", "sed", "-i", "s|"+pattern+"|API_KEY="+env.newRef+"|", "app.env")
			req, err := managedwrite.ParseSedRequest(bound, fields)
			testutil.FailErr(t, "parse", err)
			tc := env.tc
			tc.Source.History.Reads = lastRead{read}
			_, err = managedwrite.Execute(t.Context(), env.deps, tc, req)
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != policycode.EditOldStringNotFound {
				t.Fatalf("refusal = %v", err)
			}
			if got, _ := reject.Data[want].([]string); !slices.Equal(got, []string{"app.env"}) {
				t.Errorf("read %q: %s = %q in %v", read, want, got, reject.Data)
			}
		}
	}
}

// The address decides which lines a refused edit searched.
func TestARefusedSecretEditSaysHowMuchItSearched(t *testing.T) {
	env := newManagedWriteTestEnv(t)
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(env.root, "app.env"), []byte("HOST=localhost\nAPI_KEY=x\n"), 0o600))
	for script, want := range map[string]string{"1s|^API_KEY=.*$": "searched_part", "s|^TOKEN=.*$": "searched_all", "1s|^API_KEY=" + env.oldRef + "$": "searched_part", "s|^TOKEN=" + env.oldRef + "$": "searched_all"} {
		bound, fields := bindCommand(t, "sed", "sed", "-i", script+"|API_KEY="+env.newRef+"|", "app.env")
		req, err := managedwrite.ParseSedRequest(bound, fields)
		testutil.FailErr(t, "parse", err)
		_, err = managedwrite.Execute(t.Context(), env.deps, env.tc, req)
		reject := toolrejection.AsToolReject(err)
		if reject == nil || reject.Code != policycode.EditOldStringNotFound {
			t.Fatalf("%s: refusal = %v", script, err)
		}
		if got, _ := reject.Data[want].([]string); !slices.Equal(got, []string{"app.env"}) {
			t.Errorf("%s: %s = %q in %v", script, want, got, reject.Data)
		}
	}
}
