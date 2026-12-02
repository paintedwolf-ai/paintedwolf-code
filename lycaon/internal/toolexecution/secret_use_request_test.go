package toolexecution

import (
	"errors"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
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
		if !errors.As(err, &reject) || reject.Code != "SECRET_USE_SERVICE_INVALID" {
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
	if !errors.As(err, &exampleReject) || exampleReject.Code != "SECRET_USE_SERVICE_INVALID" {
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
	if !errors.As(err, &dynCredReject) || dynCredReject.Code != "SECRET_USE_SERVICE_INVALID" {
		t.Fatalf("dynamic cred option: got %v, want SECRET_USE_SERVICE_INVALID", err)
	}
	if dynCredReject.Data["secret_use_origin_example"] != "http://127.0.0.1:3000" {
		t.Fatalf("dynamic cred option origin example = %v, want http://127.0.0.1:3000", dynCredReject.Data["secret_use_origin_example"])
	}
	// URLs mentioned only in comments, echo messages, or mixed with unresolved/multiple targets must not become the origin example.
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
		if !errors.As(err, &rej) || rej.Code != "SECRET_USE_SERVICE_INVALID" {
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
		if !errors.As(err, &reject) || reject.Code != "SECRET_USE_WITHOUT_REFERENCE" {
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
		if !errors.As(err, &reject) || reject.Code != "SECRET_USE_WITHOUT_REFERENCE" {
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
	if !errors.As(err, &reject) || reject.Code != "TOOL_ARGS_INVALID" {
		return ""
	}
	tool, _ := reject.Data["tool"].(string)
	return tool
}
