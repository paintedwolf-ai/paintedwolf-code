package tools_test

import (
	"reflect"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"

	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestParseCapabilityRequestAbsent(t *testing.T) {
	req, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{"command": "echo hi"})
	if reject != nil || req != nil {
		t.Fatalf("absent capability_request = (%v, %v), want nil,nil", req, reject)
	}
}

func TestCapabilityContractIsCatalogCompiled(t *testing.T) {
	command, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract missing")
	}
	for _, capability := range []toolcontract.Capability{
		toolcontract.CapabilityHostResource, toolcontract.CapabilitySocket,
		toolcontract.CapabilityDirectIP, toolcontract.CapabilityLocalListen,
		toolcontract.CapabilityLoopbackConnect, toolcontract.CapabilityTerminalCapture,
		toolcontract.CapabilityWriteRoot, toolcontract.CapabilityCredentialStore,
	} {
		if !command.Supports(capability) {
			t.Fatalf("command lacks capability %d", capability)
		}
	}
	if reject := capabilityrequest.ValidateCapabilityContract("command", command, map[string]any{
		"capability_request": map[string]any{"loopback_connect": map[string]any{}},
	}); reject != nil {
		t.Fatalf("command loopback_connect reject = %+v", reject)
	}
	if reject := capabilityrequest.ValidateCapabilityContract("command", command, map[string]any{
		"capability_request": map[string]any{"local_listen": map[string]any{}},
	}); reject != nil {
		t.Fatalf("command local-listen reject = %+v", reject)
	}
	if reject := capabilityrequest.ValidateCapabilityContract("command", command, map[string]any{
		"capability_request": map[string]any{"write_root": filepath.Join(t.TempDir(), "cache")},
	}); reject != nil {
		t.Fatalf("command write_root reject = %+v", reject)
	}
}

func TestParseCapabilityRequestEmptyObjectRejected(t *testing.T) {
	_, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
		"capability_request": map[string]any{},
	})
	if reject == nil || reject.Code != policycode.SandboxCapabilityRequestInvalid {
		t.Fatalf("empty object reject = %+v", reject)
	}
}

func TestParseCapabilityRequestHostResources(t *testing.T) {
	req, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
		"capability_request": map[string]any{
			"host_resources": []any{"docker", "aws-cli", "docker"},
		},
	})
	if reject != nil {
		t.Fatalf("unexpected reject: %+v", reject)
	}
	if len(req.HostResources) != 2 || req.HostResources[0] != "aws-cli" || req.HostResources[1] != "docker" {
		t.Fatalf("host resources = %#v", req.HostResources)
	}
}

func TestParseCapabilityRequestDedupesAndSorts(t *testing.T) {
	req, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
		"capability_request": map[string]any{
			"socket_paths": []any{"/tmp/b.sock", "/tmp/a.sock", "/tmp/a.sock"},
		},
	})
	if reject != nil {
		t.Fatalf("unexpected reject: %+v", reject)
	}
	if len(req.SocketPaths) != 2 || req.SocketPaths[0] != "/tmp/a.sock" || req.SocketPaths[1] != "/tmp/b.sock" {
		t.Fatalf("paths = %#v", req.SocketPaths)
	}
	if req.DirectIP != nil {
		t.Fatalf("DirectIP = %#v, want nil", req.DirectIP)
	}
}

func TestParseCapabilityRequestOverCapRejected(t *testing.T) {
	paths := make([]any, 0, confine.MaxSocketGrants+1)
	for i := 0; i < confine.MaxSocketGrants+1; i++ {
		paths = append(paths, fmt.Sprintf("/tmp/overcap-%d.sock", i))
	}
	_, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
		"capability_request": map[string]any{"socket_paths": paths},
	})
	if reject == nil || reject.Code != policycode.SandboxSocketPathLimit {
		t.Fatalf("over cap reject = %+v", reject)
	}
}

func TestParseCapabilityRequestDirectIPTrue(t *testing.T) {
	req, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
		"capability_request": map[string]any{"direct_ip": true},
	})
	if reject != nil {
		t.Fatalf("unexpected reject: %+v", reject)
	}
	if req == nil || req.DirectIP == nil {
		t.Fatal("direct_ip: true must yield DirectIP")
	}
	if len(req.DirectIP.DeclaredDestinations) != 0 {
		t.Fatalf("DeclaredDestinations = %#v", req.DirectIP.DeclaredDestinations)
	}
}

func TestParseCapabilityRequestDirectIPFalseRejected(t *testing.T) {
	_, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
		"capability_request": map[string]any{"direct_ip": false},
	})
	if reject == nil || reject.Code != policycode.SandboxDirectIpRequestInvalid {
		t.Fatalf("false reject = %+v", reject)
	}
}

func TestParseCapabilityRequestDirectIPDestinationList(t *testing.T) {
	req, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
		"capability_request": map[string]any{
			"direct_ip": []any{"udp://time.nist.gov:123", "udp://time.google.com:123"},
		},
	})
	if reject != nil {
		t.Fatalf("unexpected reject: %+v", reject)
	}
	if req == nil || req.DirectIP == nil || len(req.DirectIP.DeclaredDestinations) != 2 {
		t.Fatalf("list form = %#v", req)
	}
}

func TestParseCapabilityRequestDirectIPEmptyObject(t *testing.T) {
	req, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
		"capability_request": map[string]any{
			"direct_ip": map[string]any{},
		},
	})
	if reject != nil {
		t.Fatalf("unexpected reject: %+v", reject)
	}
	if req == nil || req.DirectIP == nil {
		t.Fatal("direct_ip: {} must yield DirectIP non-nil")
	}
	if len(req.SocketPaths) != 0 {
		t.Fatalf("SocketPaths = %#v, want empty", req.SocketPaths)
	}
	if len(req.DirectIP.DeclaredDestinations) != 0 {
		t.Fatalf("DeclaredDestinations = %#v", req.DirectIP.DeclaredDestinations)
	}
}

func TestParseCapabilityRequestDirectIPDeclaredDedupesAndSorts(t *testing.T) {
	req, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
		"capability_request": map[string]any{
			"direct_ip": map[string]any{
				"declared_destinations": []any{"db.example:5432", "api.example:443", "db.example:5432", "  api.example:443  "},
			},
		},
	})
	if reject != nil {
		t.Fatalf("unexpected reject: %+v", reject)
	}
	want := []string{"api.example:443", "db.example:5432"}
	if len(req.DirectIP.DeclaredDestinations) != 2 ||
		req.DirectIP.DeclaredDestinations[0] != want[0] ||
		req.DirectIP.DeclaredDestinations[1] != want[1] {
		t.Fatalf("DeclaredDestinations = %#v, want %#v", req.DirectIP.DeclaredDestinations, want)
	}
}

func TestParseCapabilityRequestDirectIPOverCapRejected(t *testing.T) {
	dests := make([]any, 0, capabilityrequest.MaxDirectIPDeclaredDestinations+1)
	for i := 0; i < capabilityrequest.MaxDirectIPDeclaredDestinations+1; i++ {
		dests = append(dests, fmt.Sprintf("host-%d.example:1", i))
	}
	_, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
		"capability_request": map[string]any{
			"direct_ip": map[string]any{"declared_destinations": dests},
		},
	})
	if reject == nil || reject.Code != policycode.SandboxDirectIpRequestInvalid {
		t.Fatalf("over cap reject = %+v", reject)
	}
}

func TestParseCapabilityRequestDirectIPByteLimitRejected(t *testing.T) {
	tooLong := strings.Repeat("a", capabilityrequest.MaxDirectIPDeclaredBytes+1)
	_, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
		"capability_request": map[string]any{
			"direct_ip": map[string]any{
				"declared_destinations": []any{tooLong},
			},
		},
	})
	if reject == nil || reject.Code != policycode.SandboxDirectIpRequestInvalid {
		t.Fatalf("byte limit reject = %+v", reject)
	}
}

func TestParseCapabilityRequestDirectIPControlRejected(t *testing.T) {
	for _, bad := range []string{"host\x00:1", "host\n:1", "host\t:1", "host\x7f:1"} {
		_, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
			"capability_request": map[string]any{
				"direct_ip": map[string]any{
					"declared_destinations": []any{bad},
				},
			},
		})
		if reject == nil || reject.Code != policycode.SandboxDirectIpRequestInvalid {
			t.Fatalf("control reject for %q = %+v", bad, reject)
		}
	}
}

func TestParseCapabilityRequestSocketAndDirectTogether(t *testing.T) {
	req, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
		"capability_request": map[string]any{
			"socket_paths": []any{"/tmp/a.sock"},
			"direct_ip":    map[string]any{},
		},
	})
	if reject != nil {
		t.Fatalf("unexpected reject: %+v", reject)
	}
	if len(req.SocketPaths) != 1 || req.DirectIP == nil {
		t.Fatalf("combined = %#v", req)
	}
}

func TestParseCapabilityRequestUnsupportedFieldRejected(t *testing.T) {
	_, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
		"capability_request": map[string]any{"network": true},
	})
	if reject == nil || reject.Code != policycode.SandboxCapabilityRequestInvalid {
		t.Fatalf("unsupported field reject = %+v", reject)
	}
	_, reject = capabilityrequest.ParseCapabilityRequest(map[string]any{
		"capability_request": map[string]any{"socks_proxy": true},
	})
	if reject == nil || reject.Code != policycode.SandboxCapabilityRequestInvalid {
		t.Fatalf("socks_proxy under capability_request must be unsupported: %+v", reject)
	}
}

func TestParseCapabilityRequestAcceptsCatalogFields(t *testing.T) {
	payloads := map[string]any{
		"host_resources":   []any{"docker"},
		"process_control":  true,
		"credential_store": true,
		"host_execution":   true,
		"socket_paths":     []any{"/tmp/a.sock"},
		"direct_ip":        map[string]any{},
		"local_listen":     map[string]any{},
		"loopback_connect": map[string]any{},
		"write_root":       filepath.Join(t.TempDir(), "cache"),
		"read_path":        filepath.Join(t.TempDir(), "key.pem"),
	}
	for _, field := range toolcontract.CapabilityRequestFields() {
		raw, ok := payloads[field]
		if !ok {
			t.Fatalf("no parse payload for catalog field %q", field)
		}
		_, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
			"capability_request": map[string]any{field: raw},
		})
		if reject != nil {
			t.Fatalf("%s reject = %+v", field, reject)
		}
	}
}

func samePlace(entry string) (string, bool) { return entry, true }

// Host execution replaces every sandbox capability: accompanying fields are
// checked for shape and then carry nothing into the request or its identity.
func TestHostExecutionReplacesAccompanyingCapabilities(t *testing.T) {
	alone := map[string]any{"command": "docker build .", "capability_request": map[string]any{"host_execution": true}}
	aloneKey := hitl.GrantKey(hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: "command", Args: capabilityrequest.CanonicalArguments(alone, samePlace)}}).String()
	accompanying := map[string]any{
		"host_resources":   []any{"docker"},
		"process_control":  true,
		"credential_store": true,
		"socket_paths":     []any{"/tmp/a.sock"},
		"direct_ip":        map[string]any{},
		"local_listen":     map[string]any{"ports": []any{8080}},
		"loopback_connect": map[string]any{},
		"write_root":       filepath.Join(t.TempDir(), "cache"),
		"read_path":        filepath.Join(t.TempDir(), "key.pem"),
	}
	all := map[string]any{"host_execution": true}
	for field, value := range accompanying {
		all[field] = value
		for name, request := range map[string]map[string]any{field: {"host_execution": true, field: value}, "all": all} {
			args := map[string]any{"command": "docker build .", "capability_request": request}
			parsed, reject := capabilityrequest.ParseCapabilityRequest(args)
			if reject != nil || parsed == nil || !reflect.DeepEqual(*parsed, capabilityrequest.CapabilityRequest{HostExecution: true}) {
				t.Fatalf("%s: parsed (%+v, %+v), want host execution alone", name, parsed, reject)
			}
			canonical := capabilityrequest.CanonicalArguments(args, samePlace)
			if key := hitl.GrantKey(hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: "command", Args: canonical}}).String(); key != aloneKey {
				t.Fatalf("%s: grant identity differs from host execution alone", name)
			}
			if len(request) < 2 {
				t.Fatalf("%s: fixture lost its accompanying field", name)
			}
		}
	}
	for field, malformed := range map[string]any{"host_resources": []any{}, "local_listen": map[string]any{"ports": []any{"x"}}, "write_root": "relative"} {
		if _, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"host_execution": true, field: malformed}}); reject == nil {
			t.Fatalf("malformed %s beside host_execution: %+v", field, reject)
		}
	}
	if _, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{"socks_proxy": true, "capability_request": map[string]any{"host_execution": true}}); reject == nil {
		t.Fatal("socks_proxy with host_execution accepted")
	}
	untouched := map[string]any{"capability_request": map[string]any{"host_resources": []any{"docker"}, "local_listen": map[string]any{}}}
	if got := capabilityrequest.CanonicalArguments(untouched, samePlace); !reflect.DeepEqual(got, untouched) {
		t.Fatalf("sandbox request rewritten: %+v", got)
	}
}

func TestParseCapabilityRequestCredentialStore(t *testing.T) {
	req, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
		"capability_request": map[string]any{"credential_store": true},
	})
	if reject != nil || req == nil || !req.CredentialStore {
		t.Fatalf("credential_store: true = (%+v, %+v)", req, reject)
	}
	for _, invalid := range []any{false, "true", 1, map[string]any{}} {
		_, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{
			"capability_request": map[string]any{"credential_store": invalid},
		})
		if reject == nil || reject.Code != policycode.SandboxCapabilityRequestInvalid {
			t.Fatalf("credential_store: %#v reject = %+v, want SANDBOX_CAPABILITY_REQUEST_INVALID", invalid, reject)
		}
	}
	for _, toolName := range []string{"command"} {
		contract, ok := toolcontract.Lookup(toolName)
		if !ok {
			t.Fatalf("missing contract %q", toolName)
		}
		if reject := capabilityrequest.ValidateCapabilityContract("fixture", contract, map[string]any{
			"capability_request": map[string]any{"credential_store": true},
		}); reject != nil {
			t.Fatalf("%s credential_store reject = %+v", toolName, reject)
		}
	}
	for _, toolName := range []string{"terminal_open", "http_request"} {
		contract, ok := toolcontract.Lookup(toolName)
		if !ok {
			t.Fatalf("missing contract %q", toolName)
		}
		reject := capabilityrequest.ValidateCapabilityContract("fixture", contract, map[string]any{
			"capability_request": map[string]any{"credential_store": true},
		})
		if reject == nil || reject.Code != policycode.SandboxCapabilityRequestInvalid {
			t.Fatalf("%s credential_store reject = %+v, want SANDBOX_CAPABILITY_REQUEST_INVALID", toolName, reject)
		}
	}
}

func TestParseCapabilityRequestWriteRootIsClosedAndCanonical(t *testing.T) {
	base := t.TempDir()
	req, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{
		"write_root": filepath.Join(base, "cache", "..", "cache"),
	}})
	if reject != nil {
		t.Fatalf("write_root reject = %+v", reject)
	}
	if req == nil || (len(req.WriteRoots) != 1 || req.WriteRoots[0] != filepath.Join(base, "cache")) {
		t.Fatalf("write roots = %+v", req)
	}
	_, reject = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{
		"write_root": "relative/cache",
	}})
	if reject == nil || reject.Code != policycode.SandboxCapabilityRequestInvalid {
		t.Fatalf("relative write root reject = %+v", reject)
	}
}

func TestParseCapabilityRequestWriteRootDeclaresProtectedLocations(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home directory")
	}
	for _, root := range []string{home, filepath.Join(home, ".ssh"), filepath.Join(home, ".aws")} {
		req, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{
			"write_root": root,
		}})
		if reject != nil {
			t.Fatalf("declaring %q rejected: %+v; protected locations ask, they are not silently denied", root, reject)
		}
		if req == nil || (len(req.WriteRoots) != 1 || req.WriteRoots[0] != filepath.Clean(root)) {
			t.Fatalf("declared %q, parsed %+v", root, req)
		}
	}
	req, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"write_root": "/"}})
	if reject != nil || req == nil || (len(req.WriteRoots) != 1 || req.WriteRoots[0] != "/") {
		t.Fatalf("filesystem root declaration = %+v, rejection = %+v", req, reject)
	}
}

// Key paths are declarable for reads — the broker asks; only the control
// plane is refused before the ask.
func TestParseCapabilityRequestReadPathDeclares(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home directory")
	}
	req, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{
		"read_path": filepath.Join(home, ".ssh", "id_ed25519"),
	}})
	if reject != nil {
		t.Fatalf("declaring a key read rejected: %+v", reject)
	}
	if req == nil || !slices.Equal(req.ReadPaths, []string{filepath.Join(home, ".ssh", "id_ed25519")}) {
		t.Fatalf("parsed %+v", req)
	}
	_, reject = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{
		"read_path": "relative/key",
	}})
	if reject == nil || reject.Code != policycode.SandboxCapabilityRequestInvalid {
		t.Fatalf("relative read path reject = %+v", reject)
	}
}

func TestCapabilityPathAuthorityReadRefusesControlPlane(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfg)
	reject := tools.ValidateCapabilityPathAuthority(map[string]any{"capability_request": map[string]any{
		"read_path": filepath.Join(cfg, "credential-vault.age"),
	}}, "", "")
	if reject == nil || reject.Code != policycode.SandboxControlPlaneDenied {
		t.Fatalf("control-plane read path reject = %+v", reject)
	}
}

func TestCapabilityPathAuthorityWriteRefusesControlPlaneDirectory(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfg)
	reject := tools.ValidateCapabilityPathAuthority(map[string]any{"capability_request": map[string]any{
		"write_root": cfg + string(filepath.Separator),
	}}, "", "")
	if reject == nil || reject.Code != policycode.SandboxControlPlaneDenied {
		t.Fatalf("control-plane write root reject = %+v", reject)
	}
}

func TestCapabilityRequestAllowsPolicyWriteApproval(t *testing.T) {
	project := t.TempDir()
	agents := filepath.Join(project, "AGENTS.md")
	request, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{
		"read_path": agents,
	}})
	if reject != nil || request == nil || !slices.Equal(request.ReadPaths, []string{agents}) {
		t.Fatalf("governance read request = %+v reject=%+v", request, reject)
	}
	request, reject = capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{
		"write_root": agents,
	}})
	if reject != nil || request == nil || (len(request.WriteRoots) != 1 || request.WriteRoots[0] != agents) {
		t.Fatalf("policy write request = %+v reject=%+v", request, reject)
	}
}

func TestResolveCapabilitySocketsLive(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sock") //nolint:usetesting // Short socket path.
	testutil.FailErr(t, "MkdirTemp", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "svc.sock")
	ln, err := net.Listen("unix", sockPath)
	testutil.FailErr(t, "net.Listen", err)
	t.Cleanup(func() { _ = ln.Close() })

	grants, reject := capabilityrequest.ResolveCapabilitySockets(&capabilityrequest.CapabilityRequest{
		SocketPaths: []string{sockPath},
	})
	if reject != nil {
		t.Fatalf("unexpected reject: %+v", reject)
	}
	if len(grants) != 1 || grants[0].ApprovedPath != sockPath {
		t.Fatalf("grants = %#v", grants)
	}
}

func TestResolveCapabilitySocketsNotSocketRejected(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sock") //nolint:usetesting // Short socket path.
	testutil.FailErr(t, "MkdirTemp", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	filePath := filepath.Join(dir, "not-a-socket")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		testutil.FailErr(t, "os.WriteFile", err)
	}
	_, reject := capabilityrequest.ResolveCapabilitySockets(&capabilityrequest.CapabilityRequest{
		SocketPaths: []string{filePath},
	})
	if reject == nil || reject.Code != policycode.SandboxSocketPathNotSocket {
		t.Fatalf("reject = %+v", reject)
	}
}

func TestResolveCapabilitySocketsDirectOnlyNil(t *testing.T) {
	grants, reject := capabilityrequest.ResolveCapabilitySockets(&capabilityrequest.CapabilityRequest{
		DirectIP: &capabilityrequest.DirectIPRequest{},
	})
	if reject != nil || grants != nil {
		t.Fatalf("direct-only resolve = (%v, %v)", grants, reject)
	}
}

func TestCapabilityArgumentFailuresKeepTheirObservationKind(t *testing.T) {
	_, reject := capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{
		"loopback_connect": map[string]any{"ports": []any{float64(70000)}},
	}})
	if reject == nil || !reject.ArgumentValidation {
		t.Fatal("[OAR-FACT-10] failed capability argument check lost its observation kind")
	}
	completed := toolrejection.CompleteFailureMetadata(reject, "command", "fixture")
	if !completed.ArgumentValidation || completed.Code != reject.Code {
		t.Fatal("failure metadata changed the observed argument-check result")
	}
}

func TestCapabilityPathAuthorityLeavesOnlyInvokingScratch(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfg)
	scratch := filepath.Join(cfg, "scratch", "own")
	other := filepath.Join(cfg, "scratch", "other")
	testutil.FailErr(t, "create sibling scratch", os.MkdirAll(other, 0o700))
	for _, field := range []string{"read_path", "write_root"} {
		for _, path := range []string{filepath.Join(scratch, "file"), other + string(filepath.Separator), cfg + string(filepath.Separator)} {
			reject := tools.ValidateCapabilityPathAuthority(map[string]any{"capability_request": map[string]any{field: path}}, scratch, "")
			own := path == filepath.Join(scratch, "file")
			if (reject == nil) != own {
				t.Fatalf("%s %s reject=%+v", field, path, reject)
			}
		}
	}
}

func TestParseCapabilityRequestEnforcesUTF8ByteLimitsOnMultibyteBoundaries(t *testing.T) {
	// 129 two-byte runes = 129 characters (<= 256) but 258 UTF-8 bytes (> 256).
	overDirectIP := strings.Repeat("é", 129)
	withinDirectIP := strings.Repeat("é", 128) // 256 UTF-8 bytes
	if _, rej := capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"direct_ip": []any{overDirectIP}}}); rej == nil {
		t.Fatal("direct_ip exceeding 256 UTF-8 bytes accepted")
	}
	if req, rej := capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{"direct_ip": []any{withinDirectIP}}}); rej != nil || req == nil || req.DirectIP == nil || len(req.DirectIP.DeclaredDestinations) != 1 {
		t.Fatalf("direct_ip at 256 UTF-8 bytes rejected: req=%+v rej=%+v", req, rej)
	}

	// "/" + 512 two-byte runes = 513 characters (<= 1024) but 1025 UTF-8 bytes (> 1024).
	overPath := "/" + strings.Repeat("é", 512)
	withinPath := "/" + strings.Repeat("é", 511) // 1023 UTF-8 bytes
	for _, field := range []string{"write_root", "read_path"} {
		if _, rej := capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{field: overPath}}); rej == nil {
			t.Fatalf("%s exceeding 1024 UTF-8 bytes accepted", field)
		}
		if _, rej := capabilityrequest.ParseCapabilityRequest(map[string]any{"capability_request": map[string]any{field: withinPath}}); rej != nil {
			t.Fatalf("%s within 1024 UTF-8 bytes rejected: %+v", field, rej)
		}
	}
}
