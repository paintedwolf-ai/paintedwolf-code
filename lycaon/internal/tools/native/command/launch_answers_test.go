package command_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// A yes to what a call may run with holds for every program of the call, also
// after the person has answered about a file in between. A path that nobody
// answered for does not widen it, and the next call asks again.
func TestTheAnswerToACallHoldsForAllItsPrograms(t *testing.T) {
	const program = "pw-launch-tool"
	for name, tc := range map[string]struct {
		line string
		path hitl.ApprovalOptionRung
		// meanwhile runs while the card about the file is open.
		meanwhile func(t *testing.T, mgr *pipelineCheckpointMgr, chat, early, other string)
		// asksAgain is set when a program in the sandbox needs a new answer.
		// One outside it was allowed to reach everything.
		asksAgain bool
		want      []string
	}{
		"no file between":    {line: program + " one; " + program + " two", want: []string{"one", "two"}},
		"file for the chat":  {line: program + " one; cat $FILE; " + program + " two", path: hitl.ApprovalRungChat, want: []string{"one", "text", "two"}},
		"file for a day":     {line: program + " one; cat $FILE; " + program + " two", path: hitl.ApprovalRungDay, want: []string{"one", "text", "two"}},
		"file once":          {line: program + " one; cat $FILE; " + program + " two", path: hitl.ApprovalRungOnce, want: []string{"one", "text", "two"}},
		"programs in a loop": {line: "for n in one two; do " + program + " $n; cat $FILE; done", path: hitl.ApprovalRungChat, want: []string{"one", "text", "two", "text"}},
		"programs in a pipe": {line: "cat $FILE; " + program + " one | " + program + " two", path: hitl.ApprovalRungChat, want: []string{"text", "two"}},
		"a file edited":      {line: program + " one; cat $FILE; sed -i s/t/u/ a.txt; " + program + " two", path: hitl.ApprovalRungChat, want: []string{"one", "text", "two"}},
		"grant taken back": {line: program + " one; cat $FILE; " + program + " two", path: hitl.ApprovalRungChat, want: []string{"one", "text", "two"},
			meanwhile: func(t *testing.T, mgr *pipelineCheckpointMgr, _, early, _ string) {
				found, err := mgr.gate.RevokeGrant(early)
				testutil.FailErr(t, "take the earlier grant back", err)
				if !found {
					t.Error("the earlier grant was gone")
				}
			}},
		"grant by a policy": {line: program + " one; cat $FILE; " + program + " two; " + program + " three", path: hitl.ApprovalRungChat, want: []string{"one", "text", "two", "three"}, asksAgain: true,
			meanwhile: func(t *testing.T, mgr *pipelineCheckpointMgr, chat, _, other string) {
				grantPath(t, mgr, chat, "by-policy", other, func(grant *hitl.ApprovalGrant) {
					grant.GrantedByPolicy = &authzledger.PolicyIdentity{PackID: "pack", UnitID: "unit", RuleID: "rule"}
				})
			}},
	} {
		for _, capability := range []string{"host_execution", "process_control", "credential_store"} {
			t.Run(name+"/"+capability, func(t *testing.T) {
				if capability != "host_execution" {
					testutil.RequireConfinement(t, confine.Available())
				}
				bin := t.TempDir()
				testutil.FailErr(t, "write the program", os.WriteFile(filepath.Join(bin, program), []byte("#!/bin/sh\necho \"$1\"\n"), 0o755))
				t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
				outside, before, other := folderThatAsks(t), t.TempDir(), t.TempDir()
				file := filepath.Join(outside, "notes.txt")
				testutil.FailErr(t, "write the file", os.WriteFile(file, []byte("text\n"), 0o600))

				af, mgr := newPipelineApprovalFixture(t)
				reviewChanges(af, "sed", false)
				testutil.FailErr(t, "write the edited file", os.WriteFile(filepath.Join(af.Dir, "a.txt"), []byte("text\n"), 0o600))
				af.Runtime.Executor.Boundary.SetPathGrantsSource(mgr.gate.PathGrants)
				chat := ""
				mgr.answer = func(plan *hitl.ApprovalPlan) hitl.ApprovalOptionRung {
					if plan.Subject.Kind == hitl.ApprovalSubjectKind(capability) {
						return hitl.ApprovalRungOnce
					}
					if tc.meanwhile != nil {
						tc.meanwhile(t, mgr, chat, "earlier", other)
					}
					return tc.path
				}
				args := map[string]any{
					"command":            strings.ReplaceAll(tc.line, "$FILE", file),
					"capability_request": map[string]any{capability: true},
				}
				asked, fileCards := 0, 0
				for call := 1; call <= 2; call++ {
					out, err := af.Invoke(t, t.Context(), "command", args, func(ctx context.Context, args map[string]any, call tools.ToolContext) (string, error) {
						chat = call.ChatSessionID()
						if asked == 0 {
							grantPath(t, mgr, chat, "earlier", before, func(grant *hitl.ApprovalGrant) { grant.GrantedByPersonID = "person" })
						}
						return af.Runtime.Executor.Invoke(ctx, "command", args, call)
					})
					testutil.FailErr(t, "run "+tc.line, err)
					got := decodeOutcome(t, out)
					if got.Status != 0 || got.Refusal != nil || strings.Join(strings.Fields(got.Stdout), " ") != strings.Join(tc.want, " ") {
						t.Fatalf("call %d: %+v, want output %v", call, got, tc.want)
					}
					about := mgr.cardCount() - mgr.cardsAbout(hitl.ApprovalSubjectKind(capability))
					if tc.path != "" && (call == 1 || tc.path == hitl.ApprovalRungOnce) {
						fileCards++
					}
					if about != fileCards {
						t.Fatalf("call %d: asked %d times about files so far, want %d: %s", call, about, fileCards, cardTitles(mgr))
					}
					cards := mgr.cardsAbout(hitl.ApprovalSubjectKind(capability)) - asked
					want := 1
					if tc.asksAgain && capability != "host_execution" {
						want = 2
					}
					if cards != want {
						t.Fatalf("call %d: asked %d times about %s, want %d: %s", call, cards, capability, want, cardTitles(mgr))
					}
					if want == 2 && !strings.Contains(mgr.lastAbout(hitl.ApprovalSubjectKind(capability)).Presentation.Impact, other) {
						t.Fatalf("the second card does not name %s", other)
					}
					asked += cards
					if tc.meanwhile != nil {
						break
					}
				}
			})
		}
	}
}

// folderThatAsks is a folder whose files a command may not read unasked, which
// the temporary folders are not.
func folderThatAsks(t *testing.T) string {
	t.Helper()
	home := os.Getenv("PW_TEST_HOST_HOME")
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		testutil.FailErr(t, "home folder", err)
	}
	//nolint:usetesting // Temporary folders are open to reads.
	folder, err := os.MkdirTemp(home, "paintedwolf-launch-*")
	testutil.FailErr(t, "make the folder", err)
	t.Cleanup(func() { testutil.FailErr(t, "remove the folder", os.RemoveAll(folder)) })
	return folder
}

func grantPath(t *testing.T, mgr *pipelineCheckpointMgr, chat, id, path string, by func(*hitl.ApprovalGrant)) {
	t.Helper()
	grant := hitl.ApprovalGrant{
		ID: id, Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chat, ProjectID: testdbseed.DefaultProjectID,
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryPath, Pattern: path,
			Path: &pathgrant.Path{Path: path, Access: pathgrant.AccessRead, Tree: true},
		},
	}
	by(&grant)
	_, err := mgr.gate.ApplyGrant(grant)
	testutil.FailErr(t, "grant "+id, err)
}

// cardsAbout counts the cards that asked about one subject.
func (m *pipelineCheckpointMgr) cardsAbout(kind hitl.ApprovalSubjectKind) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, plan := range m.plans {
		if plan.Subject.Kind == kind {
			count++
		}
	}
	return count
}

// lastAbout returns the last card that asked about one subject.
func (m *pipelineCheckpointMgr) lastAbout(kind hitl.ApprovalSubjectKind) *hitl.ApprovalPlan {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, plan := range slices.Backward(m.plans) {
		if plan.Subject.Kind == kind {
			return plan
		}
	}
	return nil
}
