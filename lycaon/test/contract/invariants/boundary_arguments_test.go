package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestBoundaryArguments(t *testing.T) {
	t.Parallel()
	toolInputs := map[string]string{
		"lycaon/internal/toolcontract/contract.go": "package toolcontract\n",
		"lycaon/internal/tools/context.go":         "package tools\ntype ToolContext struct{}\ntype Invocation struct{ ToolName string }\n",
	}
	for name, tc := range map[string]argumentCase{
		"ingest": {
			"tool-file-ingest-is-size-bounded", "internal/tools/read.go",
			`package tools
import "os"
func probe(path string) { os.$(path) }
`, "ReadFile", "Open", 3, nil,
		},
		"delivery": {
			"no-user-text-probe-to-behavior-sink", "internal/session/message.go",
			`package session
import (
 "context"
 "strings"
 "github.com/lycaon/lycaon/internal/coordinator/anchor"
)
type delivery interface { Deliver(context.Context, string, anchor.ID, anchor.Envelope) }
type metrics interface { Emit(string) }
func probe(text string, sink delivery, stats metrics) {
 if strings.Contains(text, "start") { $ }
}
`, "sink.Deliver(nil, text, \"x\", anchor.Envelope{})", "stats.Emit(text)", 9, map[string]string{
				"lycaon/internal/coordinator/anchor/a.go": "package anchor\ntype ID string\ntype Envelope struct{}\n",
				"lycaon/internal/workflow/w.go":           "package workflow\n",
			},
		},
		"route": {
			"state-changing-routes-record-the-person-action", "internal/api/routes.go",
			`package api
import chi "github.com/go-chi/chi/v5"
type Server struct{}
func (s Server) recordPersonAction() {}
func (s Server) registerV1Operation() { s.recordPersonAction() }
func registerRootOperation() {}
const route = "/" + "x"
func probe(r chi.Router) { r.$(route, nil) }
`, "Post", "Get", 8, map[string]string{
				"lycaon/go.mod": invariantstest.FixtureModule + "require github.com/go-chi/chi/v5 v5.0.0\nreplace github.com/go-chi/chi/v5 => ../chi\n",
				"chi/go.mod":    "module github.com/go-chi/chi/v5\n\ngo 1.26\n",
				"chi/chi.go":    "package chi\ntype Router interface { Post(string, any); Get(string, any) }\n",
			},
		},
		"tool": {
			"capability-preflight-never-gates-on-a-tool-name", "internal/toolexecution/capability.go",
			`package toolexecution
import "github.com/lycaon/lycaon/internal/tools"
const command = "com" + "mand"
func probe(selected, current string, args map[string]any, tc tools.ToolContext) bool { return $ == selected }
`, "command", "current", 4, toolInputs,
		},
		"access": {
			"capability-preflight-never-gates-on-a-tool-name", "internal/toolexecution/capability.go",
			`package toolexecution
import "github.com/lycaon/lycaon/internal/tools"
type mode string
const read mode = "read"
func probe(selected string, details map[string]any, tc tools.ToolContext) bool {
 access, _ := details["access"].(string)
 alias := selected
 _, _ = access, alias
 return $ == string(read)
}
`, "alias", "access", 9, toolInputs,
		},
		"invocation": {
			"capability-preflight-never-gates-on-a-tool-name", "internal/toolexecution/capability.go",
			`package toolexecution
import "github.com/lycaon/lycaon/internal/tools"
func probe(inv tools.Invocation, access string) bool {
 var value any = $
 alias, _ := value.(string)
 return alias == "read"
}
`, "inv.ToolName", "access", 6, toolInputs,
		},
		"repository": {
			"repository-fixtures-stay-centralized", "internal/app/fixture_test.go",
			`package app
import "os/exec"
const program, verb = "git", "$"
func probe() { args := []string{verb}; exec.Command(program, args...) }
`, "init", "status", 4, map[string]string{
				"lycaon/internal/configlayout/root.go":     "package configlayout\nfunc FindModuleRoot() {}\n",
				"lycaon/internal/testutil/root.go":         "package testutil\nfunc CheckoutRoot() {}\n",
				"lycaon/internal/testutil/gittest/repo.go": "package gittest\n",
			},
		},
		"repository beside a variable": {
			"repository-fixtures-stay-centralized", "internal/app/fixture_test.go",
			`package app
import "os/exec"
const program, verb = "git", "$"
func probe(dir string) { exec.Command(program, "-C", dir, verb) }
`, "init", "status", 4, map[string]string{
				"lycaon/internal/configlayout/root.go":     "package configlayout\nfunc FindModuleRoot() {}\n",
				"lycaon/internal/testutil/root.go":         "package testutil\nfunc CheckoutRoot() {}\n",
				"lycaon/internal/testutil/gittest/repo.go": "package gittest\n",
			},
		},
		"repository beside a variable of its name": {
			"repository-fixtures-stay-centralized", "internal/app/fixture_test.go",
			`package app
import "os/exec"
const program, verb = "git", "$"
func probe() { exec.Command(program, verb); for _, verb := range []string{"log"} { _ = verb } }
`, "init", "status", 4, map[string]string{
				"lycaon/internal/configlayout/root.go":     "package configlayout\nfunc FindModuleRoot() {}\n",
				"lycaon/internal/testutil/root.go":         "package testutil\nfunc CheckoutRoot() {}\n",
				"lycaon/internal/testutil/gittest/repo.go": "package gittest\n",
			},
		},
	} {
		tc.run(t, name)
	}
}

func TestUserTextProbeControlsGuidance(t *testing.T) {
	t.Parallel()
	const deliver = "sink.Deliver(nil, text, \"x\", anchor.Envelope{})"
	const quit = "if !strings.HasPrefix(text, \"x\") { return }"
	for name, body := range map[string]struct{ controls, independent string }{
		"early return": {quit + "\n " + deliver, deliver + "\n " + quit},
		"early return from a switch": {
			"switch { case strings.Contains(text, \"x\"): return }\n " + deliver,
			"switch { case strings.Contains(text, \"x\"): stats.Emit(text) }\n " + deliver,
		},
		"skipped round": {
			"for range 2 { if strings.Contains(text, \"x\") { continue }; " + deliver + " }",
			"for range 2 { if strings.Contains(text, \"x\") { continue }; stats.Emit(text) }\n " + deliver,
		},
		"condition variable": {
			"if start := strings.Contains(text, \"x\"); start { " + deliver + " }",
			"if start := strings.Contains(text, \"x\"); start { stats.Emit(text) }\n " + deliver,
		},
	} {
		argumentCase{
			"no-user-text-probe-to-behavior-sink", "internal/session/message.go",
			`package session
import (
 "context"
 "strings"
 "github.com/lycaon/lycaon/internal/coordinator/anchor"
)
type delivery interface { Deliver(context.Context, string, anchor.ID, anchor.Envelope) }
type metrics interface { Emit(string) }
func probe(text string, sink delivery, stats metrics) {
 $
}
`, body.controls, body.independent, 9, map[string]string{
				"lycaon/internal/coordinator/anchor/a.go": "package anchor\ntype ID string\ntype Envelope struct{}\n",
				"lycaon/internal/workflow/w.go":           "package workflow\n",
			},
		}.run(t, name)
	}
}
