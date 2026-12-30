package loopwake

import (
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestHTTPWaitPortBoundsAndAuthority(t *testing.T) {
	t.Parallel()

	tctxPort80 := tools.ToolContext{
		Local: tools.InvocationLocal{
			LoopbackConnectGranted: true,
			LoopbackConnectPorts:   []uint16{80},
		},
	}

	t.Run("rejects wrapped port 65616 when port 80 is granted", func(t *testing.T) {
		t.Parallel()
		// 65616 == 65536 + 80; narrowing to uint16 would silently match granted port 80.
		if _, err := ParseHTTPReadyCondition(map[string]any{
			"kind": "http_ready",
			"url":  "http://127.0.0.1:65616/health",
		}); err == nil {
			t.Fatal("ParseHTTPReadyCondition accepted wrapped port 65616")
		}

		// Persisted condition revalidation at admission must also refuse wrapped port 65616.
		err := validateConditionAuthority([]awaitstore.Condition{
			{Kind: "http_ready", URL: "http://127.0.0.1:65616/health", Method: "GET", StatusMin: 200, StatusMax: 299},
		}, tctxPort80)
		reject := toolrejection.AsToolReject(err)
		if reject == nil || reject.Code != policycode.ToolArgsInvalid {
			t.Fatalf("validateConditionAuthority(65616) err = %v, want TOOL_ARGS_INVALID", err)
		}
	})

	t.Run("rejects zero, overflow, and empty ports at parse and admission", func(t *testing.T) {
		t.Parallel()
		for _, rawURL := range []string{
			"http://127.0.0.1:0/health",
			"http://127.0.0.1:65536/health",
			"http://127.0.0.1:99999999999/health",
			"http://127.0.0.1:/health",
			"https://example.com:65616/health",
		} {
			if _, err := ParseHTTPReadyCondition(map[string]any{"kind": "http_ready", "url": rawURL}); err == nil {
				t.Fatalf("ParseHTTPReadyCondition(%q) succeeded, want error", rawURL)
			}
			err := validateConditionAuthority([]awaitstore.Condition{{Kind: "http_ready", URL: rawURL}}, tctxPort80)
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != policycode.ToolArgsInvalid {
				t.Fatalf("validateConditionAuthority(%q) = %v, want TOOL_ARGS_INVALID", rawURL, err)
			}
		}

		err := validateConditionAuthority([]awaitstore.Condition{{Kind: "port_ready", Host: "127.0.0.1", Port: 0}}, tctxPort80)
		reject := toolrejection.AsToolReject(err)
		if reject == nil || reject.Code != policycode.ToolArgsInvalid {
			t.Fatalf("validateConditionAuthority(port_ready:0) = %v, want TOOL_ARGS_INVALID", err)
		}
	})

	t.Run("accepts valid granted ports and rejects valid ungranted ports", func(t *testing.T) {
		t.Parallel()
		for _, rawURL := range []string{
			"http://127.0.0.1/health",
			"http://127.0.0.1:80/health",
			"https://example.com/health",
		} {
			cond, err := ParseHTTPReadyCondition(map[string]any{"kind": "http_ready", "url": rawURL})
			if err != nil {
				t.Fatalf("ParseHTTPReadyCondition(%q) failed: %v", rawURL, err)
			}
			if err := validateConditionAuthority([]awaitstore.Condition{cond}, tctxPort80); err != nil {
				t.Fatalf("validateConditionAuthority(%q) failed: %v", rawURL, err)
			}
		}

		cond8080, err := ParseHTTPReadyCondition(map[string]any{"kind": "http_ready", "url": "http://127.0.0.1:8080/health"})
		if err != nil {
			t.Fatalf("ParseHTTPReadyCondition(8080) failed: %v", err)
		}
		err = validateConditionAuthority([]awaitstore.Condition{cond8080}, tctxPort80)
		reject := toolrejection.AsToolReject(err)
		if reject == nil || reject.Code != policycode.SandboxTryLoopbackConnect {
			t.Fatalf("validateConditionAuthority(8080) = %v, want %s", err, policycode.SandboxTryLoopbackConnect)
		}
		if reject.Data["port"] != uint16(8080) {
			t.Fatalf("reject port = %#v, want uint16(8080)", reject.Data["port"])
		}
	})
}

func TestReadinessNumbersCannotChangeDuringAdmission(t *testing.T) {
	for _, invalid := range []any{8080.9, "8080", nil} {
		for _, kind := range []string{"http_ready", "port_ready"} {
			args := map[string]any{"kind": kind, "port": invalid}
			if kind == "http_ready" {
				args["url"] = "http://localhost"
			}
			if _, err := resolveConditions([]any{args}); err == nil {
				t.Fatalf("%s accepted port %#v", kind, invalid)
			}
		}
	}
	for _, field := range []string{"status_min", "status_max"} {
		for _, invalid := range []any{250.5, "250", nil} {
			args := map[string]any{"kind": "http_ready", "url": "http://localhost", field: invalid}
			if _, err := resolveConditions([]any{args}); err == nil {
				t.Fatalf("accepted %s %#v", field, invalid)
			}
		}
	}
	valid, err := resolveConditions([]any{map[string]any{
		"kind": "http_ready", "url": "http://localhost:8080", "status_min": 250.0,
	}})
	if err != nil || len(valid.Conditions) != 1 || valid.Conditions[0].StatusMin != 250 || valid.Conditions[0].StatusMax != 399 {
		t.Fatalf("readiness range with omitted upper bound = %+v, %v", valid, err)
	}
}
