package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestWorkerBoundarySites(t *testing.T) {
	t.Parallel()
	for _, tc := range []argumentCase{
		{
			"stream-producer-sends-stay-cancelable", "internal/llm/modelcall/stream.go",
			`package modelcall
import "context"
type StreamChunk struct{}
func probe(ctx context.Context, out chan StreamChunk) { $ }
`, "out <- StreamChunk{}", "select { case out <- StreamChunk{}: case <-ctx.Done(): }", 4, nil,
		}, {
			"view-path-consumers-flush-through-fssync", "internal/worker/file.go",
			"package worker\nimport \"os\"\nfunc probe(f *os.File) { _ = f.$() }\n",
			"Sync", "Close", 3, policyPackages("workspace", "session", "tools", "toolhost", "layeredfs/consumer", "api/sourceapi", "fssync"),
		},
	} {
		tc.run(t, tc.rule)
	}
	t.Run("directory", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"worker-view-processes-enter-through-the-launch-helper", "internal/worker/launch.go",
			`package worker
import ("os/exec"; runner "github.com/lycaon/lycaon/internal/exec")
func probe(cmd *exec.Cmd, opts *runner.ExecOpts) { $.Dir = "/view" }
`, "cmd", "opts", 3, map[string]string{"lycaon/internal/exec/opts.go": "package exec\ntype ExecOpts struct{ Dir string }\n"},
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file)
	})
}

func TestFixtureBoundarySites(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"lycaon/cmd/sample/sample_test.go":  "package sample\n",
		"lycaon/pkg/sample/sample_test.go":  "package sample\n",
		"lycaon/test/sample/sample_test.go": "package sample\n",
	}
	t.Run("setup", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"test-main-uses-shared-setup", "internal/app/main_test.go",
			`package app
import ("testing"; "github.com/lycaon/lycaon/internal/testsetup")
func TestMain(m *testing.M) { testsetup.$(m) }
`, "TestingEnableBundledBinary", "Run", 3, invariantstest.With(tests, map[string]string{
				"lycaon/internal/testsetup/run.go": "package testsetup\nfunc TestingEnableBundledBinary(any) {}\nfunc Run(any) {}\n",
			}),
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file+":TestMain")
	})
	t.Run("pinned binary", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"git-fixtures-enable-the-pinned-binary", "internal/app/repo_test.go",
			`package app
import ("testing"; "github.com/lycaon/lycaon/internal/testutil/gittest"; "github.com/lycaon/lycaon/internal/testsetup/git")
func probe() { gittest.Init() }
func TestMain(m *testing.M) { git.$() }
`, "Inspect", "Enable", 3, invariantstest.With(tests, map[string]string{
				"lycaon/internal/testsetup/git/setup.go":   "package git\nfunc Enable() {}\nfunc Inspect() {}\n",
				"lycaon/internal/testutil/gittest/repo.go": "package gittest\nfunc Init() {}\n",
			}),
		}
		tc.checkKey(t, forbiddencalls.Family, "internal/app")
	})
	t.Run("disposable database", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"disposable-databases-use-the-fixture", "internal/app/store_test.go",
			`package app
import db "github.com/lycaon/lycaon/internal/$"
func probe() { db.Open("memory") }
`, "db", "testdbfixture", 3, invariantstest.With(tests, map[string]string{
				"lycaon/internal/db/store.go":            "package db\nfunc Open(string) {}\n",
				"lycaon/internal/testdbfixture/store.go": "package testdbfixture\nfunc Open(string) {}\n",
			}),
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file)
	})
}

func TestOutputBoundarySites(t *testing.T) {
	t.Parallel()
	t.Run("JSON", func(t *testing.T) {
		t.Parallel()
		files := policyPackages("tools/native", "scan", "repomap", "git", "webresearch", "coordinator/loopwake", "tooloutput", "worker", "session/workercompletion")
		files["lycaon/pkg/literaljson/json.go"] = "package literaljson\nfunc Marshal(any) ([]byte, error) { return nil, nil }\n"
		tc := argumentCase{
			"model-context-json-uses-literaljson", "internal/browser/result.go",
			"package browser\nimport json \"$\"\nfunc probe() { _, _ = json.Marshal(\"<tag>\") }\n",
			"encoding/json", "github.com/lycaon/lycaon/pkg/literaljson", 3, files,
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file)
	})
	t.Run("stamp", func(t *testing.T) {
		t.Parallel()
		files := map[string]string{
			"lycaon/internal/visual/sidecar.go":       "package visual\nfunc AttachToolResult(id string) VisualArtifact { return VisualArtifact{ToolCallID: id} }\n",
			"lycaon/internal/visual/storage_state.go": "package visual\nfunc metaFromRecord(rec VisualArtifact) VisualArtifact { return VisualArtifact{ToolCallID: rec.ToolCallID} }\n",
			"lycaon/internal/coordinator/promptloop/tool_result_message.go": `package promptloop
import "github.com/lycaon/lycaon/internal/visual"
func attach() visual.VisualArtifact {
 meta := visual.AttachToolResult("id")
 return meta
}
`,
		}
		files["lycaon/internal/visual/test_producer.go"] = `package visual
func init() {
 type VisualCapture struct{}
 var Out struct{ Visual VisualCapture }
 Out.Visual = VisualCapture{}
 _ = Out
}
`
		tc := argumentCase{
			"tool-visuals-attach-only-in-promptloop", "internal/visual/store.go",
			`package visual
type VisualArtifact struct{ ToolCallID, ID string }
func LiveToolRecordingMeta(id string) VisualArtifact { return VisualArtifact{ToolCallID: id} }
func prepareEntry(entry struct{ Meta VisualArtifact }) VisualArtifact { return VisualArtifact{ToolCallID: entry.Meta.ToolCallID} }
func probe() { _ = VisualArtifact{$: "id"} }
`, "ToolCallID", "ID", 5, files,
		}
		tc.checkRule(t, invariantstest.Rule(t, forbiddencalls.Family, tc.rule), tc.file+":probe")
	})
}

func TestWorkerBranchPublication(t *testing.T) {
	t.Parallel()
	const name = "worker-claims-publish-prepared-branches"
	rule := invariantstest.Rule(t, forbiddencalls.Family, name)
	support := map[string]string{
		"lycaon/internal/workerlane/preparation.go": `package workerlane
type Preparation struct{}
type Creator interface {
 CreateWorkerBranch()
 CreateStackedWorkerBranch()
 SaveBranchSourceSnapshot()
}
func (Preparation) Publish(ws Creator) {
 ws.CreateWorkerBranch()
 ws.CreateStackedWorkerBranch()
 ws.SaveBranchSourceSnapshot()
}
`,
	}
	for label, bypass := range map[string]string{
		"create":       "ws.CreateWorkerBranch()",
		"stack":        "ws.CreateStackedWorkerBranch()",
		"snapshot":     "ws.SaveBranchSourceSnapshot()",
		"method value": "_ = ws.CreateWorkerBranch",
	} {
		t.Run(label, func(t *testing.T) {
			t.Parallel()
			tc := argumentCase{
				name, "internal/worker/claim.go",
				`package worker
import "github.com/lycaon/lycaon/internal/workerlane"
func probe(p workerlane.Preparation, ws workerlane.Creator) { $ }
`, bypass, "p.Publish(ws)", 3, support,
			}
			tc.checkRule(t, rule, tc.file+":probe")
		})
	}
}
