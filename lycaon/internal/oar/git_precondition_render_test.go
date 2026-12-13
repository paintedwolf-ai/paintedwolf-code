package oar

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestGitOperationPreconditionRenderedRecoveryGuidance(t *testing.T) {
	ensureCatalog(t)
	l, err := NewLoader(schemaDir(t))
	testutil.FailErr(t, "loader", err)
	rs, err := l.LoadDir(hintsDir(t))
	testutil.FailErr(t, "load", err)
	p := NewGuardPipeline(rs, l, NewCounterStore())
	p.EnableAnchor(AnchorToolRejected)

	const sampleOID = "0123456789abcdef0123456789abcdef01234567"

	cases := []struct {
		name         string
		tool         string
		data         map[string]any
		wantCause    []string
		wantFix      []string
		forbidInCopy []string
	}{
		{
			name:      "unresolved conflicts on stash pop",
			tool:      "git_stash",
			data:      map[string]any{"reason": "unresolved_conflicts", "path": "local.txt"},
			wantCause: []string{"unresolved_conflicts", "local.txt"},
			wantFix:   []string{"Inspect the repository status"},
		},
		{
			name:      "interrupted merge autostash reports dedicated object fact",
			tool:      "git_merge",
			data:      map[string]any{"reason": "merge_autostash_in_progress", "path": "", "git_autostash_oid": sampleOID},
			wantCause: []string{"merge_autostash_in_progress", sampleOID},
			wantFix:   []string{"git show", "git stash apply " + sampleOID, "leaves .git/MERGE_AUTOSTASH in place", "confirm with the user"},
		},
		{
			name:         "malformed merge autostash marker never echoes raw bytes",
			tool:         "git_merge",
			data:         map[string]any{"reason": "merge_autostash_invalid", "path": "", "git_autostash_invalid": true},
			wantCause:    []string{"merge_autostash_invalid"},
			wantFix:      []string{"malformed .git/MERGE_AUTOSTASH", "with the user"},
			forbidInCopy: []string{"git stash apply"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gc := NewGuardContext()
			gc.Invocation.Tool = tc.tool
			gc.ObservedRejectCode = "GIT_OPERATION_PRECONDITION"
			gc.PutRejectData("GIT_OPERATION_PRECONDITION", tc.data)

			res, err := p.EvaluateBlock(context.Background(), AnchorToolRejected, gc)
			testutil.FailErr(t, "EvaluateBlock", err)
			if !res.Enforced || res.Decision == nil || res.Decision.Code != "GIT_OPERATION_PRECONDITION" {
				t.Fatalf("unexpected decision: %#v", res)
			}
			cause := res.Decision.Copy["cause"]
			fix := res.Decision.Copy["fix"]
			for _, sub := range tc.wantCause {
				if !strings.Contains(cause, sub) {
					t.Errorf("cause = %q, want substring %q", cause, sub)
				}
			}
			for _, sub := range tc.wantFix {
				if !strings.Contains(fix, sub) {
					t.Errorf("fix = %q, want substring %q", fix, sub)
				}
			}
			for _, sub := range tc.forbidInCopy {
				if strings.Contains(cause, sub) || strings.Contains(fix, sub) {
					t.Errorf("unexpected %q in cause=%q fix=%q", sub, cause, fix)
				}
			}
		})
	}
}
