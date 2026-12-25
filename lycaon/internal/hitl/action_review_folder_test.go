package hitl

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A folder the card showed answers for files the operation reads or creates in
// it. It answers for no file that would be replaced or removed, for none outside
// it, and for no rule the card did not name.
func TestAShownFolderAnswersForWhatItShowed(t *testing.T) {
	rule := ApprovalRuleMatch{Category: "path", Pattern: "secrets/**", Effect: "ask"}
	for _, folder := range []struct {
		name  string
		write bool
	}{{name: "read"}, {name: "written", write: true}} {
		for _, exists := range []bool{true, false} {
			for _, change := range []FileChangeKind{FileRead, FileContent, FileRemoval, FileMove, FileLink, FileMetadata} {
				for _, place := range []string{"in the folder", "beside it"} {
					for _, rules := range [][]ApprovalRuleMatch{nil, {rule}} {
						t.Run(folder.name+" folder, "+string(change)+" "+place, func(t *testing.T) {
							base := t.TempDir()
							shown := filepath.Join(base, "folder")
							testutil.FailErr(t, "create folder", os.MkdirAll(shown, 0o755))
							card := reviewAction(NativePathTarget{Path: shown, Write: folder.write})
							review := &CurrentActionReview{
								SessionID: "session", ActionID: "action", ActionKey: ActionKeyForCurrentReview(card),
								Cited: fileDecision().Cited, Shown: ShowAction(card),
							}
							file := filepath.Join(shown, "file")
							if place == "beside it" {
								file = filepath.Join(base, "file")
							}
							if exists {
								testutil.FailErr(t, "write file after the card", os.WriteFile(file, []byte("new"), 0o600))
							}
							step := reviewAction(NativePathTarget{Path: file, Write: change != FileRead, Change: change})
							review.ActionKey = ActionKeyForCurrentReview(step)
							step.Invocation.CurrentActionReview = review
							got := CurrentActionReviewCovers(step, &ApprovalResult{Decision: fileDecision(), MatchedRules: rules, Shown: ShowAction(step)})
							reads := change == FileRead && !folder.write
							creates := change == FileContent && folder.write && !exists
							if want := rules == nil && place == "in the folder" && (reads || creates); got != want {
								t.Errorf("exists = %v, rules = %v: covered = %v, want %v", exists, rules, got, want)
							}
						})
					}
				}
			}
		}
	}
}

func reviewAction(target NativePathTarget) ProposedAction {
	return ProposedAction{
		Invocation: ActionInvocation{Tool: "command", ActionID: "action", Files: []string{target.Path}, NativePathTargets: []NativePathTarget{target}},
		Scope:      ActionScope{SessionID: "session"},
	}
}

func fileDecision() *gate.Decision {
	return &gate.Decision{Primary: api.GateOutsideRootsRead, Cited: []gate.Fact{{Key: gate.FactKeyFilePath, Value: "folder", Source: "card"}}}
}
