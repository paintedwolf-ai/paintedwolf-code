package loopwake

import (
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/policycode"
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
