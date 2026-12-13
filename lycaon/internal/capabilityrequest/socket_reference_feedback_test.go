package capabilityrequest_test

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"gopkg.in/yaml.v3"
)

func TestSocketReferenceInSocketPathsYieldsTypedReasonAndDecision(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"encoded unix-url reference", "{{paintedwolf-socket:unix-url:/run/docker.sock}}"},
		{"plain socket reference", "{{paintedwolf-socket:/run/docker.sock}}"},
		{"unixgram socket reference", "{{paintedwolf-socket:unixgram:/tmp/service.sock}}"},
	}

	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load stock guidance catalog", err)
	hint, ok := hints.HintCodes[isolation.CodeSocketPathInvalid]
	if !ok {
		t.Fatalf("missing %s in stock guidance catalog", isolation.CodeSocketPathInvalid)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, resolveErr := confine.ResolveSocketRequest(tc.raw)
			var se *confine.SocketResolveError
			if !errors.As(resolveErr, &se) || se.Code != confine.SocketResolveInvalid || se.Reason != confine.SocketDropSocketReference {
				t.Fatalf("ResolveSocketRequest(%q) = %v, want SocketResolveInvalid with Reason=%q", tc.raw, resolveErr, confine.SocketDropSocketReference)
			}

			grants, reject := capabilityrequest.ResolveCapabilitySockets(&capabilityrequest.CapabilityRequest{
				SocketPaths: []string{tc.raw},
			})
			if len(grants) != 0 {
				t.Fatalf("invalid socket reference produced grants: %+v", grants)
			}
			if reject == nil {
				t.Fatalf("expected ToolReject for %q", tc.raw)
			}
			if reject.Code != isolation.CodeSocketPathInvalid {
				t.Fatalf("reject.Code = %q, want %q", reject.Code, isolation.CodeSocketPathInvalid)
			}
			if got := reject.Data["input_shape_reason"]; got != string(confine.SocketDropSocketReference) {
				t.Fatalf("input_shape_reason = %v, want %q", got, confine.SocketDropSocketReference)
			}
			if got, _ := reject.Data["socket_reference_in_path"].(bool); !got {
				t.Fatalf("socket_reference_in_path = %v, want true", reject.Data["socket_reference_in_path"])
			}

			facts := map[string]any{
				"paintedwolf": map[string]any{
					"rejection_code":           reject.Code,
					"rejection_reason":         reject.Data["reason"],
					"input_shape_reason":       reject.Data["input_shape_reason"],
					"socket_reference_in_path": reject.Data["socket_reference_in_path"],
				},
			}
			rendered := oarcore.RenderCopy(hint.Fix, facts)
			if strings.TrimSpace(rendered) == "" {
				t.Fatalf("expected non-empty rendered fix for %q", isolation.CodeSocketPathInvalid)
			}
			if strings.Contains(rendered, tc.raw) {
				t.Fatalf("rendered fix echoed raw invalid socket reference %q", tc.raw)
			}
		})
	}
}

func TestPolicyRefusedAbsoluteSocketTargetRetainsOwnReasonAndRule(t *testing.T) {
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load stock guidance catalog", err)
	if _, ok := hints.HintCodes[isolation.CodeSocketPathRefused]; !ok {
		t.Fatalf("missing %s in stock guidance catalog", isolation.CodeSocketPathRefused)
	}

	// Relative path (non-reference invalid syntax) keeps its own input_shape_reason.
	_, relReject := capabilityrequest.ResolveCapabilitySockets(&capabilityrequest.CapabilityRequest{
		SocketPaths: []string{"relative/service.sock"},
	})
	if relReject == nil || relReject.Code != isolation.CodeSocketPathInvalid {
		t.Fatalf("relative path reject = %+v, want SANDBOX_SOCKET_PATH_INVALID", relReject)
	}
	if relReject.Data["input_shape_reason"] != string(confine.SocketDropNotAbsolute) {
		t.Fatalf("relative path input_shape_reason = %v, want %q", relReject.Data["input_shape_reason"], confine.SocketDropNotAbsolute)
	}
	if got, _ := relReject.Data["socket_reference_in_path"].(bool); got {
		t.Fatalf("relative path unexpectedly set socket_reference_in_path=true")
	}

	// Regular file at an absolute path retains SANDBOX_SOCKET_PATH_NOT_SOCKET.
	regularFile := filepath.Join(t.TempDir(), "not-a-socket")
	testutil.FailErr(t, "write regular file", os.WriteFile(regularFile, []byte("x"), 0o600))
	_, notSockReject := capabilityrequest.ResolveCapabilitySockets(&capabilityrequest.CapabilityRequest{
		SocketPaths: []string{regularFile},
	})
	if notSockReject == nil || notSockReject.Code != isolation.CodeSocketPathNotSocket {
		t.Fatalf("regular file reject = %+v, want SANDBOX_SOCKET_PATH_NOT_SOCKET", notSockReject)
	}

	// Policy-refused absolute socket target retains SANDBOX_SOCKET_PATH_REFUSED and its own facts.
	sockDir, err := os.MkdirTemp("/tmp", "pw-sock-*")
	testutil.FailErr(t, "create short unix socket dir", err)
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "svc.sock")
	ln, err := net.Listen("unix", sockPath)
	testutil.FailErr(t, "listen unix socket", err)
	t.Cleanup(func() { _ = ln.Close() })

	refusedReject := capabilityrequest.SocketResolveReject(&confine.SocketResolveError{
		Code: confine.SocketResolveRefused,
		Path: sockPath,
		Err:  errors.New("policy refused socket target"),
	})
	if refusedReject.Code != isolation.CodeSocketPathRefused {
		t.Fatalf("refused reject code = %q, want %q", refusedReject.Code, isolation.CodeSocketPathRefused)
	}
	if _, hasRefFlag := refusedReject.Data["socket_reference_in_path"]; hasRefFlag {
		t.Fatalf("policy-refused absolute target unexpectedly set socket_reference_in_path: %+v", refusedReject.Data)
	}
	if refusedReject.Data["path"] != sockPath {
		t.Fatalf("refused reject path = %v, want %q", refusedReject.Data["path"], sockPath)
	}
}

func TestProviderRenderedSocketPathsSchemaShapePreserved(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform", "tools", "capability-request-fields.yaml"))
	testutil.FailErr(t, "read capability-request-fields.yaml", err)
	var doc struct {
		Fields map[string]map[string]any `yaml:"fields"`
	}
	testutil.FailErr(t, "unmarshal capability-request-fields.yaml", yaml.Unmarshal(raw, &doc))

	socketField := doc.Fields["socket_paths"]
	desc, _ := socketField["description"].(string)
	if strings.TrimSpace(desc) == "" {
		t.Fatal("socket_paths field description must be non-empty")
	}

	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"socket_paths": socketField,
		},
	}
	testutil.FailErr(t, "validate valid socket_paths shape", tools.ValidateToolArgs(schema, map[string]any{
		"socket_paths": []any{"/run/docker.sock"},
	}))
	if err := tools.ValidateToolArgs(schema, map[string]any{"socket_paths": "/run/docker.sock"}); err == nil {
		t.Fatal("expected non-array socket_paths to fail schema validation")
	}
}
