package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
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
			"", "wg.Add(1)", 5, policyPackages("session", "session/turnadmission", "app/security"),
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file)
	})
	t.Run("retention-closed-set-is-declared", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"retention-closed-set-is-declared", "internal/session/store.go",
			"package session\ntype state struct { bySession $ }\n",
			"map[string]bool", "bool", 2, policyPackages("llm", "coordinator/assembly", "tools/native", "settings", "secretharvest"),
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
			"O_WRONLY", "O_RDONLY", 3, nil,
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file)
	})
	t.Run("run-vars-written-by-the-primitive", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"run-vars-written-by-the-primitive", "internal/workflow/direct.go",
			"package workflow\ntype store interface { UpdateVars(); Get() }\nfunc probe(s store) { s.$() }\n",
			"UpdateVars", "Get", 3, map[string]string{
				"lycaon/internal/workflow/runstate/variables.go": "package runstate\ntype store interface { Lock(); Get(); UpdateVars() }\nfunc write(s store) { s.Lock(); s.Get(); s.UpdateVars() }\n",
			},
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file+":probe")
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
