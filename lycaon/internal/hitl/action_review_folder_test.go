package hitl

import (
	"cmp"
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
							creates := (change == FileContent || change == FileMetadata) && folder.write && !exists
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

// The yes to a command whose words name a file holds for what the command does to
// that file under the same path rule, as long as the file is the one that was
// shown. A loss the card did not state, another rule and a new link ask again.
func TestACommandsAnswerHoldsForTheFileItNames(t *testing.T) {
	decision := func(mode gate.FileMode, pattern string) *gate.Decision {
		return &gate.Decision{Primary: api.GateUserRule, Cited: []gate.Fact{
			{Key: "rule.pattern", Value: pattern, Source: gate.SourceApprovalRules},
			{Key: gate.FactKeyFileMode, Value: string(mode), Source: gate.SourceApprovalRules},
		}}
	}
	for name, tc := range map[string]struct {
		target  NativePathTarget
		pattern string
		changed bool
		covered bool
	}{
		"content":             {target: NativePathTarget{Change: FileContent, Result: "new"}, covered: true},
		"removal":             {target: NativePathTarget{Change: FileRemoval}, covered: true},
		"move":                {target: NativePathTarget{Change: FileMove}, covered: true},
		"link":                {target: NativePathTarget{Change: FileLink}},
		"loss without a copy": {target: NativePathTarget{Change: FileRemoval, RecoveryLoss: true}},
		"changed since":       {target: NativePathTarget{Change: FileRemoval}, changed: true},
		"another rule":        {target: NativePathTarget{Change: FileRemoval}, pattern: "other/**"},
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "file")
			testutil.FailErr(t, "write file", os.WriteFile(file, []byte("old"), 0o600))
			card := reviewAction(NativePathTarget{Path: file})
			shown := ShowAction(card)
			named := shown.Files[0]
			named.Change = FileNamed
			shown.Files = append(shown.Files, named)
			if tc.changed {
				testutil.FailErr(t, "change file", os.WriteFile(file, []byte("another"), 0o600))
			}
			tc.target.Path, tc.target.Write = file, true
			step := reviewAction(tc.target)
			step.Invocation.CurrentActionReview = &CurrentActionReview{
				SessionID: "session", ActionID: "action", ActionKey: ActionKeyForCurrentReview(step), Cited: decision(gate.ModeRead, "rule/**").Cited, Shown: shown,
			}
			got := CurrentActionReviewCovers(step, &ApprovalResult{Decision: decision(gate.ModeWrite, cmp.Or(tc.pattern, "rule/**")), Shown: ShowAction(step)})
			if got != tc.covered {
				t.Errorf("covered = %v, want %v", got, tc.covered)
			}
		})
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

// One answer holds for both halves of one step on a file: the content that is
// read to change it, and the staging of the content that was read. A prepared
// change shows its result, so it answers for nothing else.
func TestAnAnswerHoldsForTheOtherHalfOfOneStep(t *testing.T) {
	for name, tc := range map[string]struct {
		shown, next NativePathTarget
		later       bool
		covered     bool
	}{
		"read to change":              {shown: NativePathTarget{Write: true}, covered: true},
		"read after someone's change": {shown: NativePathTarget{Write: true}, later: true},
		"read after a prepared change": {
			shown: NativePathTarget{Write: true, Change: FileContent, Result: "write:new"}},
		"read after staging":    {shown: NativePathTarget{Write: true, Change: FileStaging}},
		"staging what was read": {next: NativePathTarget{Write: true, Change: FileStaging, Result: "write:new"}, covered: true},
		"staging another content": {
			next: NativePathTarget{Write: true, Change: FileStaging, Result: "write:new"}, later: true},
		"changing what was read": {next: NativePathTarget{Write: true, Change: FileContent, Result: "write:new"}},
		"removing what was read": {next: NativePathTarget{Write: true, Change: FileRemoval, Result: "delete:"}},
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "file")
			testutil.FailErr(t, "write file", os.WriteFile(file, []byte("old"), 0o600))
			tc.shown.Path, tc.next.Path = file, file
			card := reviewAction(tc.shown)
			review := &CurrentActionReview{SessionID: "session", ActionID: "action", Cited: fileDecision().Cited, Shown: ShowAction(card)}
			if tc.later {
				testutil.FailErr(t, "change the file after the card", os.WriteFile(file, []byte("other"), 0o600))
			}
			step := reviewAction(tc.next)
			review.ActionKey = ActionKeyForCurrentReview(step)
			step.Invocation.CurrentActionReview = review
			if got := CurrentActionReviewCovers(step, &ApprovalResult{Decision: fileDecision(), Shown: ShowAction(step)}); got != tc.covered {
				t.Errorf("covered = %v, want %v", got, tc.covered)
			}
		})
	}
}
