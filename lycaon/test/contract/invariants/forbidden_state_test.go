package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestStateBoundaries(t *testing.T) {
	t.Parallel()
	t.Run("no-exported-mutable-slice-or-map-globals", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"no-exported-mutable-slice-or-map-globals", "internal/app/data.go",
			"package app\nvar $ = []string{\"entry\"}\n",
			"Entries", "entries", 2, nil,
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file+":<package>")
	})
	t.Run("background-goroutines-pair-with-shutdown", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"background-goroutines-pair-with-shutdown", "internal/app/serve_loop.go",
			"package app\nimport \"sync\"\nfunc start(wg *sync.WaitGroup) {\n $\n go func() { defer wg.Done() }()\n}\n",
			"", "wg.Add(1)", 5, policyPackages("session", "session/turnadmission", "app/security", "coordinator/loopwake"),
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file)
		probe := argumentCase{
			"background-goroutines-pair-with-shutdown", "internal/coordinator/loopwake/probe.go",
			"package loopwake\nfunc start(g *group) {\n ctx, finish, err := g.Begin(nil)\n if err != nil { return }\n go func() { $probe(ctx) }()\n}\n",
			"", "defer finish(); ", 5, policyPackages("app", "session", "session/turnadmission", "app/security"),
		}
		probe.checkKey(t, forbiddencalls.Family, probe.file)
	})
	t.Run("retention-closed-set-is-declared", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"retention-closed-set-is-declared", "internal/session/store.go",
			"package session\ntype state struct { bySession $ }\n",
			"map[string]bool", "bool", 2, policyPackages("scopedstore", "llm", "coordinator/assembly", "coordinator/promptloop", "tools/native", "settings", "secretharvest"),
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file+"#bySession")
	})
}

func TestWriteBoundaries(t *testing.T) {
	t.Parallel()
	t.Run("durable-writes-go-through-one-door", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"durable-writes-go-through-one-door", "internal/client/save.go",
			"package client\nimport \"os\"\nfunc save(path string) { _, _ = os.OpenFile(path, os.$, 0600) }\n",
			"O_WRONLY", "O_RDONLY", 3, doorPackage,
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file)
	})
	t.Run("renames-that-compare-nothing", func(t *testing.T) {
		t.Parallel()
		root := argumentCase{
			"durable-writes-go-through-one-door", "internal/client/save.go",
			"package client\nimport \"os\"\nfunc save(root *os.Root) { _ = root.$(\"staged\", \"settings\") }\n",
			"Rename", "Link", 3, doorPackage,
		}
		root.checkKey(t, forbiddencalls.Family, root.file+":save:rename")
		door := argumentCase{
			"durable-writes-go-through-one-door", "internal/client/save.go",
			"package client\nimport \"github.com/lycaon/lycaon/internal/fseffect\"\nfunc save() { _ = fseffect.$(\"root\", \"staged\", \"settings\") }\n",
			"Rename", "RenameNoReplace", 3, doorPackage,
		}
		door.checkKey(t, forbiddencalls.Family, door.file+":save:rename")
		kernel := argumentCase{
			"durable-writes-go-through-one-door", "internal/client/save.go",
			"package client\nimport \"syscall\"\nfunc save() { _ = syscall.$(\"staged\", \"settings\") }\n",
			"Rename", "Link", 3, doorPackage,
		}
		kernel.checkKey(t, forbiddencalls.Family, kernel.file+":save:rename")
	})
	t.Run("structured-cloud-exemption-allows-only-its-rename", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"durable-writes-go-through-one-door", "cmd/codegen-detection-packs/structured_cloud.go",
			"package main\nimport \"os\"\nfunc generateStructuredCloudPacksWithCatalog() { _ = os.Rename$ }\n",
			"; _ = os.WriteFile(\"x\", nil, 0600)", "", 3, doorPackage,
		}
		// The fixture holds one file, so only that file's exemptions can match.
		rule := invariantstest.Rule(t, forbiddencalls.Family, tc.rule)
		var own []invariants.Exemption
		for _, exemption := range rule.Exempt {
			if strings.HasPrefix(exemption.Key, tc.file) {
				own = append(own, exemption)
			}
		}
		rule.Exempt = own
		tc.checkRule(t, rule, tc.file+":generateStructuredCloudPacksWithCatalog")
	})
	t.Run("run-vars-written-by-the-primitive", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"run-vars-written-by-the-primitive", "internal/workflow/direct.go",
			"package workflow\ntype store interface { Lock(); UpdateVars(); Get() }\nfunc probe(s store) { s.Lock(); s.Get(); s.$() }\n",
			"UpdateVars", "Get", 3, map[string]string{
				"lycaon/internal/workflow/runstate/variables.go": "package runstate\ntype Variables struct{}\nfunc (Variables) stampLocked() {}\n",
			},
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file+":probe")

		// Another function may take the lock and hand over its release.
		for name, enter := range map[string]string{
			"no lock":         "func (Asks) enter(v runstate.Variables) func() { return func() {} }",
			"lock on release": "func (Asks) enter(v runstate.Variables) func() { return func() { v.Lock() } }",
			"lock given back": "func (Asks) enter(v runstate.Variables) func() { defer v.Lock()(); return func() {} }",
			"no release":      "func (Asks) enter(v runstate.Variables) { v.Lock() }",
		} {
			t.Run(name, func(t *testing.T) {
				handed := argumentCase{
					tc.rule, "internal/workflow/handed.go",
					"package workflow\nimport \"github.com/lycaon/lycaon/internal/workflow/runstate\"\ntype Asks struct{}\n$\nfunc probe(a Asks, v runstate.Variables) { a.enter(v); v.StampLocked() }\n",
					enter, "func (Asks) enter(v runstate.Variables) func() { return v.Lock() }", 5, map[string]string{
						"lycaon/internal/workflow/runstate/variables.go": "package runstate\ntype Variables struct{}\nfunc (Variables) Lock() func() { return nil }\nfunc (Variables) StampLocked() {}\nfunc (Variables) stampLocked() {}\n",
					},
				}
				handed.checkKey(t, forbiddencalls.Family, handed.file+":probe:stamp-lock")
			})
		}
	})
	t.Run("run-vars-primitive-takes-no-run", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"run-vars-primitive-takes-no-run", "internal/workflow/runstate/variables.go",
			"package runstate\ntype WorkflowRun struct{}\ntype RunVarsMutation struct{}\nfunc probe(arg *$) {}\n",
			"WorkflowRun", "RunVarsMutation", 4, nil,
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file+":probe")
	})
}

func TestPermittedWritersRequireFreshLoad(t *testing.T) {
	t.Parallel()
	tc := argumentCase{
		"run-vars-written-by-the-primitive", "internal/workflow/runstate/variables.go",
		"package runstate\ntype Variables struct{}\nfunc (v Variables) Get() {}\nfunc (v Variables) UpdateVars() {}\nfunc (v Variables) stampLocked() { $v.UpdateVars() }\n",
		"", "v.Get(); ", 5, map[string]string{
			"lycaon/internal/workflow/approval_service.go": "package workflow\ntype Approvals struct{}\nfunc (a Approvals) Lock() {}\nfunc (a Approvals) Get() {}\nfunc (a Approvals) CommitBlueprintApproval() {}\nfunc (a Approvals) recordHumanApproval() { a.Lock(); a.Get(); a.CommitBlueprintApproval() }\n",
		},
	}
	tc.checkRule(t, invariantstest.Rule(t, forbiddencalls.Family, tc.rule), tc.file+":Variables.stampLocked:load")

	// The load may stand in the function that is handed the write.
	tc.source = "package runstate\ntype Variables struct{}\nfunc (v Variables) Get() {}\nfunc (v Variables) UpdateVars() {}\nfunc (v Variables) stampLocked() { v.writeVarsLocked(func() { v.UpdateVars() }) }\nfunc (v Variables) writeVarsLocked(write func()) { $ }\n"
	tc.good = "v.Get(); write()"
	for name, bad := range map[string]string{"loader never loads": "write()", "loader loads too late": "write(); v.Get()"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			handed := tc
			handed.bad = bad
			handed.checkRule(t, invariantstest.Rule(t, forbiddencalls.Family, tc.rule), tc.file+":Variables.stampLocked:load")
		})
	}
}

// doorPackage declares the renames of the write door for a fixture.
var doorPackage = map[string]string{
	"lycaon/internal/fseffect/rename.go": "package fseffect\nfunc Rename(root, from, to string) error { return nil }\nfunc RenameNoReplace(root, from, to string) error { return nil }\n",
}
