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
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func setupSocketGuidanceFormatter(t *testing.T) (*guidance.HintConfig, *guidance.StaticRejectFormatter) {
	t.Helper()
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(engine))
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load stock guidance catalog", err)
	return hints, guidance.NewStaticRejectFormatter(hints)
}

func TestSocketReferenceInSocketPathsYieldsTypedReasonAndDecision(t *testing.T) {
	hints, formatter := setupSocketGuidanceFormatter(t)
	entry, ok := hints.HintCodes[isolation.CodeSocketPathInvalid]
	if !ok {
		t.Fatalf("missing %s in stock guidance catalog", isolation.CodeSocketPathInvalid)
	}

	// Rehearse every registered SANDBOX_SOCKET_PATH_INVALID scenario through
	// production ScenarioVars + StaticRejectFormatter (oarcopy.FactsFromData + Pongo2).
	renderedByScenario := make(map[string]*guidance.RejectBlock, len(entry.Scenarios))
	for _, sc := range entry.Scenarios {
		vars := guidance.ScenarioVars(entry, sc)
		raw, err := formatter.Format(isolation.CodeSocketPathInvalid, vars)
		testutil.FailErr(t, "format registered scenario "+sc.ID, err)
		parsed, err := formatter.Parse(raw)
		testutil.FailErr(t, "parse registered scenario "+sc.ID, err)
		if parsed.Code != isolation.CodeSocketPathInvalid || parsed.What == "" || parsed.Cause == "" || parsed.Fix == "" {
			t.Fatalf("scenario %s missing structured fields: %+v", sc.ID, parsed)
		}
		if strings.Contains(raw, "{{") || strings.Contains(raw, "{%") {
			t.Fatalf("scenario %s leaked template syntax:\n%s", sc.ID, raw)
		}
		renderedByScenario[sc.ID] = parsed
	}
	baseScenario := renderedByScenario["command_socket_path_invalid"]
	refScenario := renderedByScenario["command_socket_reference_in_socket_paths"]
	if baseScenario == nil || refScenario == nil {
		t.Fatalf("expected both registered SANDBOX_SOCKET_PATH_INVALID scenarios, got keys %v", renderedByScenario)
	}
	if refScenario.Fix == baseScenario.Fix || refScenario.Cause == baseScenario.Cause {
		t.Fatalf("registered socket_reference_in_path scenario did not select distinct guidance branch")
	}

	// Render a non-reference invalid path through production ResolveCapabilitySockets -> formatter.
	_, relReject := capabilityrequest.ResolveCapabilitySockets(&capabilityrequest.CapabilityRequest{
		SocketPaths: []string{"relative/service.sock"},
	})
	if relReject == nil || relReject.Code != isolation.CodeSocketPathInvalid {
		t.Fatalf("relative path reject = %+v, want %s", relReject, isolation.CodeSocketPathInvalid)
	}
	relRaw, err := formatter.Format(relReject.Code, relReject.Data)
	testutil.FailErr(t, "format relative socket reject", err)
	relParsed, err := formatter.Parse(relRaw)
	testutil.FailErr(t, "parse relative socket reject", err)

	cases := []struct {
		name string
		raw  string
	}{
		{"encoded unix-url reference", "{{paintedwolf-socket:unix-url:/run/docker.sock}}"},
		{"plain socket reference", "{{paintedwolf-socket:/run/docker.sock}}"},
		{"unixgram socket reference", "{{paintedwolf-socket:unixgram:/tmp/service.sock}}"},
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

			// Production fact extraction & reject formatting directly from reject.Data.
			rawBlock, err := formatter.Format(reject.Code, reject.Data)
			testutil.FailErr(t, "format socket reference reject", err)
			parsed, err := formatter.Parse(rawBlock)
			testutil.FailErr(t, "parse socket reference reject", err)
			if parsed.Code != isolation.CodeSocketPathInvalid || parsed.What == "" || parsed.Cause == "" || parsed.Fix == "" {
				t.Fatalf("rendered reject missing structured fields: %+v", parsed)
			}
			if strings.Contains(rawBlock, tc.raw) {
				t.Fatalf("rendered reject echoed raw invalid socket reference %q", tc.raw)
			}
			if strings.Contains(rawBlock, "{{") || strings.Contains(rawBlock, "{%") {
				t.Fatalf("rendered reject leaked template syntax:\n%s", rawBlock)
			}
			if parsed.Fix != refScenario.Fix {
				t.Fatalf("live reject Fix diverged from registered socket_reference_in_path scenario")
			}
			if parsed.Fix == relParsed.Fix || parsed.Cause == relParsed.Cause {
				t.Fatalf("socket reference reject did not select distinct remedy/cause from non-reference invalid path")
			}
		})
	}
}

func TestRealWorkingAndRefusedAbsoluteSocketsThroughResolver(t *testing.T) {
	hints, formatter := setupSocketGuidanceFormatter(t)
	if _, ok := hints.HintCodes[isolation.CodeSocketPathRefused]; !ok {
		t.Fatalf("missing %s in stock guidance catalog", isolation.CodeSocketPathRefused)
	}

	// 1. Real working absolute Unix domain socket resolves cleanly through production resolver.
	workDir, err := os.MkdirTemp("/tmp", "pw-sock-ok-*")
	testutil.FailErr(t, "create short unix socket dir", err)
	t.Cleanup(func() { _ = os.RemoveAll(workDir) })
	workSockPath := filepath.Join(workDir, "svc.sock")
	workLn, err := net.Listen("unix", workSockPath)
	testutil.FailErr(t, "listen working unix socket", err)
	t.Cleanup(func() { _ = workLn.Close() })

	workGrants, workReject := capabilityrequest.ResolveCapabilitySockets(&capabilityrequest.CapabilityRequest{
		SocketPaths: []string{workSockPath},
	})
	if workReject != nil {
		t.Fatalf("working absolute socket unexpectedly rejected: %+v", workReject)
	}
	if len(workGrants) != 1 || workGrants[0].ApprovedPath != workSockPath || workGrants[0].ResolvedPath == "" {
		t.Fatalf("working absolute socket grants = %+v, want 1 resolved grant for %q", workGrants, workSockPath)
	}

	// 2. Actual refused absolute socket target (controlled permission denial on parent dir)
	// resolves to SocketResolveRefused through the real confine.ResolveSocketRequest resolver.
	refusedDir, err := os.MkdirTemp("/tmp", "pw-sock-ref-*")
	testutil.FailErr(t, "create refused unix socket dir", err)
	t.Cleanup(func() {
		_ = os.Chmod(refusedDir, 0o700)
		_ = os.RemoveAll(refusedDir)
	})
	refusedSockPath := filepath.Join(refusedDir, "svc.sock")
	refusedLn, err := net.Listen("unix", refusedSockPath)
	testutil.FailErr(t, "listen refused unix socket", err)
	t.Cleanup(func() {
		_ = os.Chmod(refusedDir, 0o700)
		_ = refusedLn.Close()
	})
	testutil.FailErr(t, "chmod 0000 refused socket dir", os.Chmod(refusedDir, 0o000))

	_, resolveErr := confine.ResolveSocketRequest(refusedSockPath)
	var se *confine.SocketResolveError
	if !errors.As(resolveErr, &se) || se.Code != confine.SocketResolveRefused {
		t.Fatalf("ResolveSocketRequest(%q) = %v, want SocketResolveRefused", refusedSockPath, resolveErr)
	}

	refusedGrants, refusedReject := capabilityrequest.ResolveCapabilitySockets(&capabilityrequest.CapabilityRequest{
		SocketPaths: []string{refusedSockPath},
	})
	if len(refusedGrants) != 0 {
		t.Fatalf("refused absolute socket produced grants: %+v", refusedGrants)
	}
	if refusedReject == nil || refusedReject.Code != isolation.CodeSocketPathRefused {
		t.Fatalf("refused reject = %+v, want %q", refusedReject, isolation.CodeSocketPathRefused)
	}
	if _, hasRefFlag := refusedReject.Data["socket_reference_in_path"]; hasRefFlag {
		t.Fatalf("refused absolute target unexpectedly set socket_reference_in_path: %+v", refusedReject.Data)
	}
	if refusedReject.Data["path"] != refusedSockPath {
		t.Fatalf("refused reject path = %v, want %q", refusedReject.Data["path"], refusedSockPath)
	}

	refusedRaw, err := formatter.Format(refusedReject.Code, refusedReject.Data)
	testutil.FailErr(t, "format refused socket reject", err)
	refusedParsed, err := formatter.Parse(refusedRaw)
	testutil.FailErr(t, "parse refused socket reject", err)
	if refusedParsed.Code != isolation.CodeSocketPathRefused || refusedParsed.Fix == "" {
		t.Fatalf("refused reject missing structured code/fix: %+v", refusedParsed)
	}

	// 3. Relative path (non-reference invalid syntax) keeps its own input_shape_reason.
	_, relReject := capabilityrequest.ResolveCapabilitySockets(&capabilityrequest.CapabilityRequest{
		SocketPaths: []string{"relative/service.sock"},
	})
	if relReject == nil || relReject.Code != isolation.CodeSocketPathInvalid {
		t.Fatalf("relative path reject = %+v, want %s", relReject, isolation.CodeSocketPathInvalid)
	}
	if relReject.Data["input_shape_reason"] != string(confine.SocketDropNotAbsolute) {
		t.Fatalf("relative path input_shape_reason = %v, want %q", relReject.Data["input_shape_reason"], confine.SocketDropNotAbsolute)
	}
	if got, _ := relReject.Data["socket_reference_in_path"].(bool); got {
		t.Fatalf("relative path unexpectedly set socket_reference_in_path=true")
	}

	// 4. Regular file at an absolute path retains SANDBOX_SOCKET_PATH_NOT_SOCKET.
	regularFile := filepath.Join(t.TempDir(), "not-a-socket")
	testutil.FailErr(t, "write regular file", os.WriteFile(regularFile, []byte("x"), 0o600))
	_, notSockReject := capabilityrequest.ResolveCapabilitySockets(&capabilityrequest.CapabilityRequest{
		SocketPaths: []string{regularFile},
	})
	if notSockReject == nil || notSockReject.Code != isolation.CodeSocketPathNotSocket {
		t.Fatalf("regular file reject = %+v, want %s", notSockReject, isolation.CodeSocketPathNotSocket)
	}
	notSockRaw, err := formatter.Format(notSockReject.Code, notSockReject.Data)
	testutil.FailErr(t, "format not-socket reject", err)
	notSockParsed, err := formatter.Parse(notSockRaw)
	testutil.FailErr(t, "parse not-socket reject", err)

	// 5. Socket reference reject produces distinct code and remedy from both refused and not-socket.
	_, refReject := capabilityrequest.ResolveCapabilitySockets(&capabilityrequest.CapabilityRequest{
		SocketPaths: []string{"{{paintedwolf-socket:unix-url:/run/docker.sock}}"},
	})
	if refReject == nil {
		t.Fatal("expected socket reference reject")
	}
	refRaw, err := formatter.Format(refReject.Code, refReject.Data)
	testutil.FailErr(t, "format socket reference reject", err)
	refParsed, err := formatter.Parse(refRaw)
	testutil.FailErr(t, "parse socket reference reject", err)
	if refusedParsed.Fix == refParsed.Fix || refusedParsed.Fix == notSockParsed.Fix || refParsed.Fix == notSockParsed.Fix {
		t.Fatalf("distinct socket failure modes collapsed onto identical remedies")
	}
}

func TestProviderProjectedSocketPathsSchemaShapePreserved(t *testing.T) {
	cfg, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load production tool schema catalog", err)
	meta, ok := cfg.ToolMeta("command")
	if !ok {
		t.Fatal("command tool metadata missing from catalog")
	}

	projected := tools.ProjectProviderToolMeta(tools.ToolMeta{
		Name:        "command",
		Description: meta.Description,
		ArgsSchema:  meta.ArgsSchema,
	})
	testutil.FailErr(t, "validate provider root schema", tools.ValidateFunctionParametersRoot(projected.ArgsSchema))

	props, _ := projected.ArgsSchema["properties"].(map[string]any)
	capReq, _ := props["capability_request"].(map[string]any)
	capProps, _ := capReq["properties"].(map[string]any)
	socketField, _ := capProps["socket_paths"].(map[string]any)
	if socketField == nil {
		t.Fatalf("provider-projected command schema dropped capability_request.socket_paths: %+v", capProps)
	}

	if gotType, _ := socketField["type"].(string); gotType != "array" {
		t.Fatalf("projected socket_paths type = %q, want array", gotType)
	}
	if socketField["minItems"] != 1 || socketField["maxItems"] != 8 {
		t.Fatalf("projected socket_paths bounds = %v/%v, want 1/8", socketField["minItems"], socketField["maxItems"])
	}
	items, _ := socketField["items"].(map[string]any)
	if items == nil || items["type"] != "string" {
		t.Fatalf("projected socket_paths items = %+v, want string", items)
	}
	desc, _ := socketField["description"].(string)
	if strings.TrimSpace(desc) == "" {
		t.Fatal("provider-projected socket_paths field description must be non-empty")
	}

	testutil.FailErr(t, "validate valid socket_paths shape against projected command schema", tools.ValidateToolArgs(projected.ArgsSchema, map[string]any{
		"command": "true",
		"capability_request": map[string]any{
			"socket_paths": []any{"/run/docker.sock"},
		},
	}))
	if err := tools.ValidateToolArgs(projected.ArgsSchema, map[string]any{
		"command": "true",
		"capability_request": map[string]any{
			"socket_paths": "/run/docker.sock",
		},
	}); err == nil {
		t.Fatal("expected non-array socket_paths to fail projected command schema validation")
	}
}
