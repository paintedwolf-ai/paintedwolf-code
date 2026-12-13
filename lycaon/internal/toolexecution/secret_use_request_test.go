package toolexecution

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/credentialstore/credentialstoretest"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"mvdan.cc/sh/v3/syntax"
)

func TestSecretUseRequiresExplicitHTTPOriginsAndManagedReference(t *testing.T) {
	const reference = "{{paintedwolf-secret:9451ac87-2ef0-4647-b55d-92fda6921ec9}}"
	args := func(service any) map[string]any {
		return map[string]any{"command": "setup --password " + reference, "secret_use": map[string]any{"services": []any{service}}}
	}
	for _, service := range []string{"http://localhost:8080", "https://example.test/", "http://[::1]:9090"} {
		recipients, err := parseSecretUse("command", catalogContract(t, "command"), args(service))
		testutil.FailErr(t, "parse service permission", err)
		if len(recipients.recipients) != 1 {
			t.Fatal("missing recipient")
		}
	}
	for _, tc := range []struct {
		service any
		kind    string
	}{
		{"http://user:pass@example.test", "has_credentials"},
		{"http://example.test/login", "has_path"},
		{"http://example.test?", "has_path"},
		{"http://example.test#fragment", "has_path"},
		{"ftp://example.test", "not_http"},
		{"paintedwolf-secret://9451ac87-2ef0-4647-b55d-92fda6921ec9", "not_http"},
		{"localhost:3000", "not_http"},
		{"http://localhost:0", "unparseable"},
		{"http://localhost:65536", "unparseable"},
		{reference, "reference"},
		{42, "unparseable"},
	} {
		_, err := parseSecretUse("command", catalogContract(t, "command"), args(tc.service))
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != policycode.SecretUseServiceInvalid {
			t.Fatalf("service %v: got %v, want SECRET_USE_SERVICE_INVALID", tc.service, err)
		}
		if reject.Data["field"] != "secret_use.services[0]" {
			t.Fatalf("service %v: field = %v, want secret_use.services[0]", tc.service, reject.Data["field"])
		}
		if reject.Data["secret_use_entry_kind"] != tc.kind {
			t.Fatalf("service %v: kind = %v, want %s", tc.service, reject.Data["secret_use_entry_kind"], tc.kind)
		}
	}
	// When the command contains exactly one native curl target origin, the rejection carries it as an example.
	_, err := parseSecretUse("command", catalogContract(t, "command"), map[string]any{
		"command":    "curl -s -u admin:" + reference + " http://127.0.0.1:3000/api/dashboards",
		"secret_use": map[string]any{"services": []any{reference}},
	})
	var exampleReject *toolrejection.ToolReject
	if !errors.As(err, &exampleReject) || exampleReject.Code != policycode.SecretUseServiceInvalid {
		t.Fatalf("origin example: got %v, want SECRET_USE_SERVICE_INVALID", err)
	}
	if exampleReject.Data["secret_use_origin_example"] != "http://127.0.0.1:3000" {
		t.Fatalf("origin example = %v, want http://127.0.0.1:3000", exampleReject.Data["secret_use_origin_example"])
	}
	// Dynamic credential option with sole literal target preserves the origin example.
	_, err = parseSecretUse("command", catalogContract(t, "command"), map[string]any{
		"command":    `curl -s -u admin:"$PASS" http://127.0.0.1:3000/api/dashboards # ` + reference,
		"secret_use": map[string]any{"services": []any{reference}},
	})
	var dynCredReject *toolrejection.ToolReject
	if !errors.As(err, &dynCredReject) || dynCredReject.Code != policycode.SecretUseServiceInvalid {
		t.Fatalf("dynamic cred option: got %v, want SECRET_USE_SERVICE_INVALID", err)
	}
	if dynCredReject.Data["secret_use_origin_example"] != "http://127.0.0.1:3000" {
		t.Fatalf("dynamic cred option origin example = %v, want http://127.0.0.1:3000", dynCredReject.Data["secret_use_origin_example"])
	}
	// URLs in comments, echo output, or mixed with unresolved/multiple targets
	// must not become the origin example.
	for _, cmd := range []string{
		"# http://comment.example:3000\necho http://log.example:3000 && TOKEN='" + reference + "' ./app",
		"curl -s -u admin:" + reference + " http://127.0.0.1:3000/ && curl -s http://127.0.0.1:4000/",
		`curl -s -u admin:` + reference + ` http://127.0.0.1:3000/ && curl -s "$OTHER_URL"`,
	} {
		_, err := parseSecretUse("command", catalogContract(t, "command"), map[string]any{
			"command":    cmd,
			"secret_use": map[string]any{"services": []any{reference}},
		})
		var rej *toolrejection.ToolReject
		if !errors.As(err, &rej) || rej.Code != policycode.SecretUseServiceInvalid {
			t.Fatalf("cmd %q: got %v, want SECRET_USE_SERVICE_INVALID", cmd, err)
		}
		if _, hasExample := rej.Data["secret_use_origin_example"]; hasExample {
			t.Fatalf("cmd %q: unexpected origin example %v", cmd, rej.Data["secret_use_origin_example"])
		}
	}
	// A reference only in secret_use.services does not satisfy the reference requirement.
	refOnlyInServices := map[string]any{
		"command":    "setup",
		"secret_use": map[string]any{"services": []any{reference}},
	}
	if _, err := parseSecretUse("command", catalogContract(t, "command"), refOnlyInServices); err == nil {
		t.Fatal("reference only in secret_use.services must be refused")
	} else {
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != policycode.SecretUseWithoutReference {
			t.Fatalf("reference only in services: got %v, want SECRET_USE_WITHOUT_REFERENCE", err)
		}
	}
	// Tools that launch no process refuse the declaration, typed, including
	// the outbound HTTP request a command's curl becomes.
	for _, tool := range []string{"write", "http_request"} {
		if _, err := parseSecretUse(tool, catalogContract(t, tool), args("https://example.test")); invalidArguments(err) != tool {
			t.Fatalf("%s accepted secret_use or refused untyped: %v", tool, err)
		}
	}
	noReference := args("https://example.test")
	noReference["command"] = "setup"
	if _, err := parseSecretUse("command", catalogContract(t, "command"), noReference); err == nil {
		t.Fatal("service permission without a managed value")
	} else {
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != policycode.SecretUseWithoutReference {
			t.Fatalf("missing structured rejection: %v", err)
		}
	}
}

func TestServiceConnectionAuthorityDoesNotDependOnDisplayLabels(t *testing.T) {
	declaration, err := parseSecretUse("command", catalogContract(t, "command"), map[string]any{
		"command": "setup {{paintedwolf-secret:9451ac87-2ef0-4647-b55d-92fda6921ec9}}",
		"secret_use": map[string]any{"services": []any{
			"https://localhost", "http://[::1]:8080", "http://127.0.0.1:8080", "https://service.test:9090",
		}},
	})
	testutil.FailErr(t, "parse declared service ports", err)
	for i := range declaration.recipients {
		declaration.recipients[i].Label = "Service display name"
	}
	ctx := withSecretUse(t.Context(), declaration)
	if !slices.Equal(secretUseConnectPorts(ctx), []uint16{443, 8080}) {
		t.Fatal("display labels changed the declared local connection authority")
	}
	if argvSecretRecipientsLocal(ctx) {
		t.Fatal("a declared remote service counted as a local recipient")
	}
}

// A process handoff is local unless it names a service beyond loopback.
func TestArgvSecretRecipientsLocalFollowsDeclaredServices(t *testing.T) {
	if !argvSecretRecipientsLocal(t.Context()) {
		t.Fatal("a process handoff without declared services is not local")
	}
	declaration, err := parseSecretUse("command", catalogContract(t, "command"), map[string]any{
		"command":    "setup {{paintedwolf-secret:9451ac87-2ef0-4647-b55d-92fda6921ec9}}",
		"secret_use": map[string]any{"services": []any{"http://localhost:8080", "http://127.0.0.1:8081", "http://[::1]:9090"}},
	})
	testutil.FailErr(t, "parse loopback services", err)
	if !argvSecretRecipientsLocal(withSecretUse(t.Context(), declaration)) {
		t.Fatal("loopback-only services are not local")
	}
}

// invalidArguments returns the tool a TOOL_ARGS_INVALID rejection names, or
// "" for any other error.
func invalidArguments(err error) string {
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.ToolArgsInvalid {
		return ""
	}
	tool, _ := reject.Data["tool"].(string)
	return tool
}

func TestCommandUsesBoundSecretVariableTaintMatrix(t *testing.T) {
	t.Parallel()

	bindings := map[string]string{"DB_PASS": "{{paintedwolf-secret:9451ac87-2ef0-4647-b55d-92fda6921ec9}}"}
	if commandUsesBoundSecretVariable(map[string]any{"command": "echo $DB_PASS"}, nil) {
		t.Fatal("nil bindings must return false")
	}
	if commandUsesBoundSecretVariable(map[string]any{"command": "   "}, bindings) {
		t.Fatal("blank command must return false")
	}
	if commandUsesBoundSecretVariable(map[string]any{"command": "if then ("}, bindings) {
		t.Fatal("unparseable command must return false")
	}

	// wordLiteral edge cases.
	if _, ok := wordLiteral(nil); ok {
		t.Fatal("nil word must not be literal")
	}
	parseWord := func(src string) *syntax.Word {
		f, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(src), "")
		testutil.FailErr(t, "parse "+src, err)
		return f.Stmts[0].Cmd.(*syntax.CallExpr).Args[0]
	}
	if got, ok := wordLiteral(parseWord(`'sgl'`)); !ok || got != "sgl" {
		t.Fatalf("sgl = (%q, %v)", got, ok)
	}
	if got, ok := wordLiteral(parseWord(`"dbl"`)); !ok || got != "dbl" {
		t.Fatalf("dbl = (%q, %v)", got, ok)
	}
	if _, ok := wordLiteral(parseWord(`"x$Y"`)); ok {
		t.Fatal("dynamic dbl must not be literal")
	}
	if _, ok := wordLiteral(parseWord(`$(echo x)`)); ok {
		t.Fatal("cmd subst must not be literal")
	}

	cases := []struct {
		name string
		cmd  string
		want bool
	}{
		{"direct_arg", `curl -u admin:"$DB_PASS" http://localhost:3000`, true},
		{"prefix_assign", `PASS="$DB_PASS" ./app`, true},
		{"taint_and_use", `COPY="$DB_PASS"; ./app "$COPY"`, true},
		{"taint_then_overwrite", `DB_PASS=plain; ./app "$DB_PASS"`, false},
		{"unset_clears_taint", `unset -v DB_PASS; ./app "$DB_PASS"`, false},
		{"export_decl_taint", `export COPY="$DB_PASS"; ./app "$COPY"`, true},
		{"export_decl_clear", `export DB_PASS=plain; ./app "$DB_PASS"`, false},
		{"export_naked", `export DB_PASS; ./app "$DB_PASS"`, true},
		{"binary_cmd_rhs", `true && ./app "$DB_PASS"`, true},
		{"block_stmt", `{ ./app "$DB_PASS"; }`, true},
		{"subshell_stmt", `( ./app "$DB_PASS" )`, true},
		{"if_then_else_cond", `if true; then echo ok; else ./app "$DB_PASS"; fi`, true},
		{"if_no_use", `if true; then X="$DB_PASS"; else Y=1; fi; echo plain`, false},
		{"while_loop", `while false; do ./app "$DB_PASS"; done`, true},
		{"for_loop_word", `for x in "$DB_PASS"; do echo "$x"; done`, true},
		{"for_loop_body", `for x in a b; do ./app "$DB_PASS"; done`, true},
		{"case_word", `case "$DB_PASS" in *) echo ok;; esac`, true},
		{"case_body", `case a in a) ./app "$DB_PASS";; esac`, true},
		{"func_decl", `f() { ./app "$DB_PASS"; }`, true},
		{"redir_expansion", `echo hi > "$DB_PASS"`, true},
		{"test_clause_default", `[[ -n "$DB_PASS" ]]`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := commandUsesBoundSecretVariable(map[string]any{"command": tc.cmd}, bindings)
			if got != tc.want {
				t.Fatalf("cmd %q = %v, want %v", tc.cmd, got, tc.want)
			}
		})
	}
}

func TestDescribeOutsideSinkAndClassifyPlace(t *testing.T) {
	t.Parallel()

	const ref = "{{paintedwolf-secret:9451ac87-2ef0-4647-b55d-92fda6921ec9}}"
	curlFacts := toolcontract.OperationFacts{
		Identity: "curl",
		Contract: toolcontract.Contract{SecretReferenceArgs: []string{"headers"}},
		Commands: []toolcontract.CommandSpecification{{
			Name: "curl",
			Forms: []toolcontract.OptionForm{
				{Spellings: []string{"-H"}, Arity: 1, ValueRole: "header"},
				{Spellings: []string{"--custom-path"}, Arity: 1, ValueRole: "path"},
			},
		}},
	}
	argv := &commandprogram.ArgvReview{
		Command:    "curl",
		ValueSinks: map[string]string{"-H": "header"},
		PairSinks:  map[string]string{"--arg": "value"},
		Options: []commandprogram.ReviewedOption{
			{Option: "-H", Values: []string{ref}},
			{Option: "-o", Values: []string{ref}},
		},
	}
	data := describeOutsideSink(curlFacts, argv, map[string]any{"headers": ref, "output": ref}, "/output")
	if data["secret_place"] != "path" || data["field"] != "-o" {
		t.Fatalf("path option data = %+v", data)
	}
	if other, _ := data["secret_other_references_resolve"].(bool); !other {
		t.Fatalf("expected secret_other_references_resolve=true, got %+v", data)
	}

	// Non-sink option & custom path option.
	argvNonSink := &commandprogram.ArgvReview{
		Command: "curl",
		Options: []commandprogram.ReviewedOption{{Option: "--user-agent", Values: []string{ref}}},
	}
	if place, field := classifyOutsideSinkPlace(curlFacts, argvNonSink, []string{"-H"}, ""); place != "non_sink_option" || field != "--user-agent" {
		t.Fatalf("non_sink_option = (%q, %q)", place, field)
	}
	if !isPathOption(curlFacts, "--custom-path") || isPathOption(curlFacts, "--user-agent") {
		t.Fatal("isPathOption catalog check failed")
	}

	// PathTargets branch.
	argvPathTarget := &commandprogram.ArgvReview{
		Command:     "cat",
		PathTargets: []commandprogram.PathTarget{{Path: ref}},
	}
	if place, field := classifyOutsideSinkPlace(curlFacts, argvPathTarget, nil, ""); place != "path" || field != "path" {
		t.Fatalf("path target = (%q, %q)", place, field)
	}

	// External & builtin fallbacks.
	extFacts := toolcontract.OperationFacts{
		Identity: "external",
		Contract: toolcontract.Contract{Owner: "processes", SecretReferenceArgs: []string{"command", "env"}},
	}
	extData := describeOutsideSink(extFacts, nil, map[string]any{"env": ref, "command": ref}, "")
	if extData["secret_refused_external"] != true || extData["secret_place"] != "non_sink_option" || extData["field"] != "command" {
		t.Fatalf("external data = %+v", extData)
	}
	builtinFacts := toolcontract.OperationFacts{Identity: "printf"}
	if place, field := classifyOutsideSinkPlace(builtinFacts, nil, nil, ""); place != "builtin_argument" || field != "printf" {
		t.Fatalf("builtin = (%q, %q)", place, field)
	}
	if place, field := classifyOutsideSinkPlace(curlFacts, nil, nil, "/target_file"); place != "path" || field != "target_file" {
		t.Fatalf("clean path fallback = (%q, %q)", place, field)
	}
}

func TestSecretsBindingsAndLiveVariables(t *testing.T) {
	var nilSecrets *Secrets
	if b, err := nilSecrets.SecretBindings(t.Context(), "p", "c"); err != nil || b != nil {
		t.Fatalf("nil SecretBindings = (%v, %v)", b, err)
	}
	if n, o, err := nilSecrets.LiveSecretVariables(t.Context(), "p", "c"); err != nil || n != nil || o != 0 {
		t.Fatalf("nil LiveSecretVariables = (%v, %d, %v)", n, o, err)
	}

	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "bind-chat", testdbseed.DefaultProjectID)
	values := credentialstoretest.Open(t, credentialstore.Slot{
		Path:      filepath.Join(t.TempDir(), credentialstore.VaultBasename),
		Namespace: credentialstore.NamespaceManagedSecrets,
		Context:   "test managed secret",
	}, func(id string) bool { _, err := uuid.Parse(id); return err == nil })
	svc := secretcap.NewWithStore(database, values, nil)
	s := &Secrets{}
	s.SetSecretResolver(svc)

	// Empty bindings before mint.
	if b, err := s.SecretBindings(t.Context(), testdbseed.DefaultProjectID, "bind-chat"); err != nil || b != nil {
		t.Fatalf("empty SecretBindings = (%v, %v)", b, err)
	}
	meta, err := svc.Generate(t.Context(), secretcap.GenerateRequest{
		ProjectID: testdbseed.DefaultProjectID, ChatSessionID: "bind-chat", SessionID: "bind-chat",
		OperationID: "bind-op-1", Name: "Bind Key", Variable: "BIND_KEY", Purpose: "test",
	})
	testutil.FailErr(t, "generate bind key", err)
	bindings, err := s.SecretBindings(t.Context(), testdbseed.DefaultProjectID, "bind-chat")
	testutil.FailErr(t, "SecretBindings", err)
	if bindings["BIND_KEY"] != meta.Reference {
		t.Fatalf("bindings[BIND_KEY] = %q, want %q", bindings["BIND_KEY"], meta.Reference)
	}
	names, omitted, err := s.LiveSecretVariables(t.Context(), testdbseed.DefaultProjectID, "bind-chat")
	testutil.FailErr(t, "LiveSecretVariables", err)
	if len(names) != 1 || names[0] != "BIND_KEY" || omitted != 0 {
		t.Fatalf("LiveSecretVariables = (%v, %d)", names, omitted)
	}
	s.SetSecretResolver(nil)
}

func TestServiceConnectionReviewFollowsLiveChatAuthority(t *testing.T) {
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "open approval store", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	secrets := &Secrets{Approvals: &Approvals{approvalGate: gate}}
	ports := []uint16{8080, 9090}
	ctx := withSecretUse(t.Context(), &secretUseDeclaration{connectPorts: slices.Clone(ports)})
	check := func(chat, project string, want []uint16) {
		t.Helper()
		tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "worker", RootSessionID: chat, ProjectID: project}}
		if got := secrets.requestedServiceConnections(ctx, tc); !slices.Equal(got, want) {
			t.Fatalf("connections for %s/%s = %v, want %v", chat, project, got, want)
		}
		if !slices.Equal(secretUseConnectPorts(ctx), ports) {
			t.Fatal("grant lookup changed declared ports")
		}
	}
	grant := func(id string, port hitl.LocalPort) {
		t.Helper()
		applied, err := gate.ApplyGrant(hitl.ApprovalGrant{
			ID: id, Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat", ProjectID: "project",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryLocalPort, LocalPort: &port, Pattern: port.Pattern()},
		})
		testutil.FailErr(t, "apply port grant", err)
		if !applied {
			t.Fatalf("port grant %s was not applied", id)
		}
	}
	check("chat", "project", ports)
	grant("listen", hitl.LocalPort{AnyPort: true, Listen: true})
	check("chat", "project", ports)
	grant("first", hitl.LocalPort{Port: 8080, Connect: true})
	check("chat", "project", []uint16{9090})
	grant("all", hitl.LocalPort{AnyPort: true, Connect: true})
	check("chat", "project", nil)
	check("other", "project", ports)
	check("chat", "other", ports)
	revoked, err := gate.RevokeGrant("all")
	testutil.FailErr(t, "revoke port grant", err)
	if !revoked {
		t.Fatal("port grant was not revoked")
	}
	check("chat", "project", []uint16{9090})
}
