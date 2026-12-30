package mutation

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestRewritePreviewPreservesSourceAndOutputFailure(t *testing.T) {
	const before = "package p\nfunc f() int { return 1 + 2 }\n"
	h := newHarness(t, map[string]string{"main.go": before})
	result := h.runAs(h.invocation(), failingPreviewWriter{}, "", "code-rewrite", "--path", "main.go", "--pattern", "1 + 2", "--rewrite", "3", "--dry-run")
	if !errors.Is(result.err, commandprogram.ErrConsumerClosed) || h.read("main.go") != before || result.result.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("preview failure: %+v %v", result.result, result.err)
	}
	noMatch := h.run("", "code-rewrite", "--path", "main.go", "--pattern", "2 + 3", "--rewrite", "4", "--dry-run")
	if noMatch.err != nil || noMatch.stdout != "" {
		t.Fatalf("no match: %q %v", noMatch.stdout, noMatch.err)
	}
}

type failingPreviewWriter struct{}

func (failingPreviewWriter) Write([]byte) (int, error) { return 0, commandprogram.ErrConsumerClosed }

func TestRewritePreviewLineBoundaries(t *testing.T) {
	h := newHarness(t, nil)
	for _, tc := range []struct{ before, after, want string }{
		{"", "new", "@@ -0,0 +1,1 @@\n+new\n\\ No newline at end of file\n"},
		{"old\r\n", "new\r\n", "-old\r\n+new\r\n"},
		{"old\n", "", "@@ -1,1 +0,0 @@\n-old\n"},
	} {
		var out bytes.Buffer
		inv := &invocation{ctx: t.Context(), owners: h.owners, stdout: &out}
		if err := inv.previewRewrite("file", tc.before, tc.after); err != nil {
			t.Fatalf("preview: %v", err)
		}
		if !strings.Contains(out.String(), tc.want) {
			t.Fatalf("preview %q want %q", out.String(), tc.want)
		}
	}
}

func TestCodeRewriteReleasesCapturedSourceMemory(t *testing.T) {
	const changedSrc = "package p\nfunc f() int { return 1 + 2 }\n"
	const unchangedSrc = "package p\nfunc g() int { return 9 + 9 }\n"

	cases := []struct {
		name  string
		files map[string]string
		argv  []string
	}{
		{
			name:  "dry-run changed",
			files: map[string]string{"a.go": changedSrc, "b.go": changedSrc},
			argv:  []string{"code-rewrite", "--path", "a.go", "--path", "b.go", "--pattern", "1 + 2", "--rewrite", "3", "--dry-run"},
		},
		{
			name:  "dry-run unchanged",
			files: map[string]string{"a.go": unchangedSrc, "b.go": unchangedSrc},
			argv:  []string{"code-rewrite", "--path", "a.go", "--path", "b.go", "--pattern", "1 + 2", "--rewrite", "3", "--dry-run"},
		},
		{
			name:  "apply changed",
			files: map[string]string{"a.go": changedSrc, "b.go": changedSrc},
			argv:  []string{"code-rewrite", "--path", "a.go", "--path", "b.go", "--pattern", "1 + 2", "--rewrite", "3"},
		},
		{
			name:  "apply unchanged",
			files: map[string]string{"a.go": unchangedSrc, "b.go": unchangedSrc},
			argv:  []string{"code-rewrite", "--path", "a.go", "--path", "b.go", "--pattern", "1 + 2", "--rewrite", "3"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.files)
			memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 1 << 20})
			testutil.FailErr(t, "NewProgramMemory", err)
			h.owners.Revisions.Memory = memory
			r := h.run("", tc.argv...)
			if r.err != nil || r.result.Status != 0 {
				t.Fatalf("code-rewrite failed: %+v err=%v stderr=%q", r.result, r.err, r.stderr)
			}
			if got := memory.InUse(); got != (toolcontract.ProgramMemoryUsage{}) {
				t.Fatalf("memory charge leaked after code-rewrite: %+v", got)
			}
		})
	}
}
