package contract

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/test/contract/internal/toolfixture"
)

// I11 — worker multi-root + no-folder coherence (parallel to I10).

func TestWorkerMultiRootDiscoveryUnionFind(t *testing.T) {
	fix := newMultiRootFixture(t)
	tc := fix.tctx("worker-2")
	tc.Identity.Agent = "explore_readonly"
	out := assertRootProgramSuccess(t, rootProgram(t, `find . "$(native_path -- @lycaon-den)" -name '*-sentinel.txt'`, tc))
	if !strings.Contains(out, "primary-sentinel.txt") || !strings.Contains(out, filepath.Join(fix.secondaryDir, "secondary-sentinel.txt")) {
		t.Fatalf("worker root discovery=%q", out)
	}
}

func TestWorkerZeroRootsStructuredReject(t *testing.T) {
	f := toolfixture.NewProgramFixture(t)
	// No worker job is allocated here: a rootless session cannot claim a project branch.
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{Agent: "explore_readonly"}}
	for _, source := range []string{"cat x.go", "find .", "rg pattern .", "ls .", "pwd"} {
		t.Run(source, func(t *testing.T) {
			out, err := f.Invoke(t, source, tc)
			code := toolRejectCode(err)
			if out.Refusal != nil {
				code = out.Refusal.Code
			}
			if code != "PROJECT_HAS_NO_ROOTS" {
				t.Fatalf("no-root worker program: code=%s outcome=%+v error=%v", code, out, err)
			}
		})
	}
}
