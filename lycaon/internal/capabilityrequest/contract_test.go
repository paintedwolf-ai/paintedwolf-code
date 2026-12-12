package capabilityrequest_test

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestValidateCapabilityContractUnsupportedAndSupported(t *testing.T) {
	t.Parallel()

	absPath := filepath.Join(t.TempDir(), "target")
	cases := []struct {
		name       string
		capability toolcontract.Capability
		wantName   string
		args       map[string]any
	}{
		{
			name:       "process_control",
			capability: toolcontract.CapabilityProcessControl,
			wantName:   "process_control",
			args:       map[string]any{"capability_request": map[string]any{"process_control": true}},
		},
		{
			name:       "credential_store",
			capability: toolcontract.CapabilityCredentialStore,
			wantName:   "credential_store",
			args:       map[string]any{"capability_request": map[string]any{"credential_store": true}},
		},
		{
			name:       "host_execution",
			capability: toolcontract.CapabilityHostExecution,
			wantName:   "host_execution",
			args:       map[string]any{"capability_request": map[string]any{"host_execution": true}},
		},
		{
			name:       "host_resource",
			capability: toolcontract.CapabilityHostResource,
			wantName:   "host_resource",
			args:       map[string]any{"capability_request": map[string]any{"host_resources": []any{"db"}}},
		},
		{
			name:       "socket",
			capability: toolcontract.CapabilitySocket,
			wantName:   "socket",
			args:       map[string]any{"capability_request": map[string]any{"socket_paths": []any{absPath}}},
		},
		{
			name:       "direct_ip",
			capability: toolcontract.CapabilityDirectIP,
			wantName:   "direct_ip",
			args: map[string]any{
				"capability_request": map[string]any{
					"direct_ip": map[string]any{"declared_destinations": []any{"1.2.3.4:443"}},
				},
			},
		},
		{
			name:       "local_listen",
			capability: toolcontract.CapabilityLocalListen,
			wantName:   "local_listen",
			args: map[string]any{
				"capability_request": map[string]any{
					"local_listen": map[string]any{"ports": []any{float64(8080)}},
				},
			},
		},
		{
			name:       "loopback_connect",
			capability: toolcontract.CapabilityLoopbackConnect,
			wantName:   "loopback_connect",
			args: map[string]any{
				"capability_request": map[string]any{
					"loopback_connect": map[string]any{"ports": []any{float64(8080)}},
				},
			},
		},
		{
			name:       "write_root",
			capability: toolcontract.CapabilityWriteRoot,
			wantName:   "write_root",
			args: map[string]any{
				"capability_request": map[string]any{
					"write_root": map[string]any{"paths": []any{absPath}},
				},
			},
		},
		{
			name:       "read_path",
			capability: toolcontract.CapabilityReadPath,
			wantName:   "read_path",
			args: map[string]any{
				"capability_request": map[string]any{
					"read_path": map[string]any{"paths": []any{absPath}},
				},
			},
		},
		{
			name:       "terminal_capture",
			capability: toolcontract.CapabilityTerminalCapture,
			wantName:   "terminal_capture",
			args:       map[string]any{"terminal_capture": true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reject := capabilityrequest.ValidateCapabilityContract("test_tool", toolcontract.Contract{}, tc.args)
			if reject == nil {
				t.Fatalf("expected reject for unsupported %s", tc.wantName)
			}
			if reject.Code != isolation.CodeCapabilityRequestInvalid {
				t.Fatalf("reject code = %q, want %q", reject.Code, isolation.CodeCapabilityRequestInvalid)
			}
			if got := reject.Data["capability"]; got != tc.wantName {
				t.Fatalf("reject capability = %v, want %q", got, tc.wantName)
			}

			allowed := capabilityrequest.ValidateCapabilityContract("test_tool", toolcontract.Contract{Capabilities: tc.capability}, tc.args)
			if allowed != nil {
				t.Fatalf("expected supported %s to pass, got %+v", tc.wantName, allowed)
			}
		})
	}
}

func TestValidateNativeSocketSupport(t *testing.T) {
	t.Parallel()

	socketPath := filepath.Join(t.TempDir(), "s.sock")
	nativeContract := toolcontract.Contract{SocketArg: "unix_socket"}

	if reject := capabilityrequest.ValidateNativeSocketSupport(nativeContract, nil, socketref.Adapter{Native: socketref.NoRealization}); reject != nil {
		t.Fatalf("empty paths should pass, got %+v", reject)
	}
	if reject := capabilityrequest.ValidateNativeSocketSupport(toolcontract.Contract{}, []string{socketPath}, socketref.Adapter{Native: socketref.NoRealization}); reject != nil {
		t.Fatalf("non-native contract should pass, got %+v", reject)
	}
	if reject := capabilityrequest.ValidateNativeSocketSupport(nativeContract, []string{socketPath}, socketref.Adapter{Native: socketref.RetainedObject}); reject != nil {
		t.Fatalf("retained-object adapter should pass, got %+v", reject)
	}

	for _, mode := range []socketref.Enforcement{socketref.NoRealization, socketref.KernelPathname} {
		reject := capabilityrequest.ValidateNativeSocketSupport(nativeContract, []string{socketPath}, socketref.Adapter{Native: mode})
		if reject == nil {
			t.Fatalf("mode %q: expected refusal", mode)
		}
		if reject.Code != isolation.CodeSocketPathRefused {
			t.Fatalf("mode %q: code = %q, want %q", mode, reject.Code, isolation.CodeSocketPathRefused)
		}
		if reject.Data["path"] != socketPath || reject.Data["enforcement"] != string(mode) {
			t.Fatalf("mode %q: unexpected reject data %+v", mode, reject.Data)
		}
	}
}
