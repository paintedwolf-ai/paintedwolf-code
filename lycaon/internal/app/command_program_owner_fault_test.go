package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// refusingDocuments fails the accepted-document read of one path the way the
// host's document reader does.
type refusingDocuments struct {
	editorDocumentsAdapter
	path string
	err  error
}

func (d refusingDocuments) OpenDocument(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (tools.EditorDocumentText, bool, error) {
	if path == d.path {
		return tools.EditorDocumentText{}, false, d.err
	}
	return d.editorDocumentsAdapter.OpenDocument(ctx, projectID, branch, rootID, path)
}

// A project write either changes the target's bytes or refuses with a code and
// leaves them unchanged; it never ends as a failure with no stated reason.
func TestProgramProjectWritesChangeBytesOrRefuseWithACode(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_BYPASS_APPROVALS", "0")
	t.Setenv("LYCAON_SANDBOX", "on")
	writes := []struct {
		source, want string
	}{
		{"printf 'after\\n' > target.txt", "after\n"},
		{"printf 'after\\n' >> target.txt", "before\nafter\n"},
		{"cat input.txt > target.txt", "after\n"},
	}
	refusals := []struct {
		name string
		err  error
		code policycode.Code
	}{
		{"accepted", nil, policycode.Code{}},
		{"confinement", fmt.Errorf("document core confinement: %w", confine.RequireApplied(false)), policycode.ConfinementUnavailable},
		{"untyped", errors.New("document store closed"), policycode.ToolOwnerFailed},
	}
	for _, write := range writes {
		for _, refusal := range refusals {
			t.Run(write.source+"/"+refusal.name, func(t *testing.T) {
				f, service, _ := documentProgram(t)
				testutil.FailErr(t, "target", os.WriteFile(filepath.Join(f.Dir, "target.txt"), []byte("before\n"), 0o644))
				testutil.FailErr(t, "input", os.WriteFile(filepath.Join(f.Dir, "input.txt"), []byte("after\n"), 0o644))
				if refusal.err != nil {
					prev := f.Context
					f.Context = func(dir string, tc *tools.ToolContext) {
						prev(dir, tc)
						tc.Source.EditorDocuments = refusingDocuments{editorDocumentsAdapter{service: service}, "target.txt", refusal.err}
					}
				}
				outcome := callDocumentProgram(t, f, write.source)
				disk, err := os.ReadFile(filepath.Join(f.Dir, "target.txt"))
				testutil.FailErr(t, "target after write", err)
				if refusal.code == "" {
					if outcome.Status != 0 || outcome.Refusal != nil || string(disk) != write.want {
						t.Fatalf("accepted write did not change bytes: outcome=%+v disk=%q", outcome, disk)
					}
					return
				}
				if outcome.Refusal == nil || outcome.Refusal.Code != refusal.code || outcome.Status == 0 || string(disk) != "before\n" {
					t.Fatalf("write settled without its code: outcome=%+v disk=%q", outcome, disk)
				}
			})
		}
	}
}
