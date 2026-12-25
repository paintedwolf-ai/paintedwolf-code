//go:build darwin || linux

package commands

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// sensitiveNames are the files of seedSensitive that ask when named.
var sensitiveNames = []string{".env", "server.pem", ".ssh"}

// seedSensitive fills dir with ordinary files, a credential file, a key and,
// where dir is the home folder, a key place. Every file holds one line.
func seedSensitive(t *testing.T, dir string) {
	t.Helper()
	for _, path := range []string{"a.txt", "sub/b.txt", ".env", "sub/.env", "sub/server.pem", ".ssh/known"} {
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(filepath.Join(dir, path)), 0o755))
		testutil.FailErr(t, "seed "+path, os.WriteFile(filepath.Join(dir, path), []byte("alpha\n"), 0o644))
	}
	testutil.FailErr(t, "link to the credential file", os.Symlink(".env", filepath.Join(dir, "settings")))
}

// feedbackCodes lists what the host told the agent with a call's result.
func (s *commandProgramSession) feedbackCodes(t *testing.T, callID string) []string {
	t.Helper()
	messages, err := s.h.Store.Transcript.GetMessages(t.Context(), s.session)
	testutil.FailErr(t, "get messages", err)
	var codes []string
	for _, message := range messages {
		if message.Role == wire.MessageRoleTool && message.ToolResult != nil && message.ToolResult.ToolCallID == callID {
			for _, feedback := range message.ToolResult.Feedback {
				codes = append(codes, feedback.Code)
			}
		}
	}
	return codes
}

// requireWalkWithout checks a finished walk: it did the rest, showed no
// sensitive file, asked about none, and said that it left some out.
func requireWalkWithout(t *testing.T, s *commandProgramSession, plans []wire.ApprovalPlan, says string) {
	t.Helper()
	outcome := s.outcome(t, "program-1")
	if outcome.State != "completed" || outcome.StopCode != "" || outcome.Refusal != nil {
		t.Errorf("the walk ended early: %+v %+v", outcome, outcome.Refusal)
	}
	if !strings.Contains(outcome.Stdout, says) {
		t.Errorf("the output %q lacks %q", outcome.Stdout, says)
	}
	for _, name := range sensitiveNames {
		if strings.Contains(outcome.Stdout+outcome.Stderr, name) {
			t.Errorf("the output shows %s:\n%s%s", name, outcome.Stdout, outcome.Stderr)
		}
		for _, plan := range plans {
			for _, subject := range plan.PathSubjects {
				if strings.Contains(subject.Path, name) {
					t.Errorf("asked about %s, which no command named", subject.Path)
				}
			}
		}
	}
	if codes := s.feedbackCodes(t, "program-1"); !slices.Contains(codes, policycode.FilesLeftOut.String()) {
		t.Errorf("the result does not say that files were left out: %v", codes)
	}
}

// Allowed to read a folder outside the project, a walk leaves out what would
// ask when named, does the rest and says so. OUT is the home folder.
func TestAWalkOfAnAllowedFolderLeavesOutSensitiveFiles(t *testing.T) {
	outside := outsideCommandFolder(t)
	t.Setenv("HOME", outside)
	seedSensitive(t, outside)
	p := newProgramHost(t, gate.PostureBalanced)
	for command, says := range map[string]string{
		"grep -rn alpha OUT":              "sub/b.txt",
		"grep -Rn alpha OUT":              "sub/b.txt",
		"rg -n --hidden -uu alpha OUT":    "sub/b.txt",
		"find OUT":                        "sub/b.txt",
		"find -L OUT -type f":             "sub/b.txt",
		"find OUT -type f -exec cat {} +": "alpha",
		"ls -aR OUT":                      "b.txt",
		"du -a OUT":                       "sub/b.txt",
	} {
		for _, option := range []string{"once", "path_access_chat"} {
			t.Run(command+"/"+option, func(t *testing.T) {
				s := p.program(t, strings.ReplaceAll(command, "OUT", outside), "")
				var plans []wire.ApprovalPlan
				for _, checkpoint := range runCommandWithApprovals(t, s, option) {
					plans = append(plans, checkpoint.ToolApproval.Plan)
				}
				requireWalkWithout(t, s, plans, says)
			})
		}
	}
	t.Run("a file named after the walk asks", func(t *testing.T) {
		s := p.program(t, strings.ReplaceAll("grep -rn alpha OUT/sub; cat OUT/sub/.env", "OUT", outside), "")
		if plans := allowEveryCard(t, s); len(plans) != 2 {
			t.Errorf("%d approvals, want one for the folder and one for the file", len(plans))
		}
		if out := s.outcome(t, "program-1").Stdout; !strings.HasSuffix(out, "\nalpha\n") {
			t.Errorf("the allowed file was not read: %q", out)
		}
	})
}

// The same holds in the project, where an ordinary walk asks nothing.
func TestAWalkOfTheProjectLeavesOutSensitiveFiles(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	project := func(t *testing.T, command string) (string, *commandProgramSession) {
		folder, s := savedFolder(t, p, command, "")
		seedSensitive(t, filepath.Join(folder, "work"))
		return filepath.Join(folder), s
	}
	for command, says := range map[string]string{
		"grep -rn alpha work":                           "sub/b.txt",
		"git init -q . ; rg -n --hidden -uu alpha work": "sub/b.txt",
		"find work":                                  "sub/b.txt",
		"ls -aR work":                                "b.txt",
		"diff -r work saved":                         "Only in work: a.txt",
		"cp -r work copy && ls -aR copy":             "b.txt",
		"tar -cf all.tar work && tar -tf all.tar":    "sub/b.txt",
		"zip -q -r all.zip work && unzip -l all.zip": "sub/b.txt",
	} {
		t.Run(command, func(t *testing.T) {
			_, s := project(t, command)
			plans := allowEveryCard(t, s)
			if len(plans) != 0 {
				t.Errorf("%d approvals for a walk of the project, want none", len(plans))
			}
			requireWalkWithout(t, s, plans, says)
		})
	}
	t.Run("a named file asks and is read", func(t *testing.T) {
		_, s := project(t, "grep -rn alpha work work/.env")
		if plans := allowEveryCard(t, s); len(plans) != 1 {
			t.Errorf("%d approvals, want one for the named file", len(plans))
		}
		out := s.outcome(t, "program-1").Stdout
		if !strings.Contains(out, "work/.env:1:alpha") || strings.Contains(out, "server.pem") {
			t.Errorf("want the named file and not the found one:\n%s", out)
		}
	})
	for command, moved := range map[string]string{"rm -r work": "", "mv work moved": "moved"} {
		t.Run(command, func(t *testing.T) {
			folder, s := project(t, command)
			allowEveryCard(t, s)
			requireFileState(t, filepath.Join(folder, "work"), gone)
			if moved != "" {
				requireFileState(t, filepath.Join(folder, moved, "sub", ".env"), "alpha\n")
			}
		})
	}
}
