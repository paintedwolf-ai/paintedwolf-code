package settings_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func approvalStoreWithRule(t *testing.T, tool, effect string) *settings.ApprovalStore {
	t.Helper()
	return approvalStoreWithYAML(t, "rules:\n  - category: tool\n    pattern: "+tool+"\n    effect: "+effect+"\n")
}

func approvalStoreWithYAML(t *testing.T, body string) *settings.ApprovalStore {
	t.Helper()
	path := filepath.Join(t.TempDir(), "approvals.yaml")
	testutil.FailErr(t, "store released rule", os.WriteFile(path, []byte(body), 0o600))
	store, err := settings.NewApprovalStoreAt(path)
	testutil.FailErr(t, "open approval store", err)
	return store
}

// A stored rule for a retired editor decides each change of an existing file
// and nothing else.
func TestStoredRuleForARetiredEditorDecidesEdits(t *testing.T) {
	for _, name := range toolcontract.RetiredEditors() {
		for _, effect := range []string{"deny", "ask"} {
			gate := settings.NewRuleApprovalGate(approvalStoreWithRule(t, name, effect), settingstest.EmptySources())
			for _, edits := range []bool{true, false} {
				result, err := gate.Evaluate(context.Background(), hitl.ProposedAction{Invocation: hitl.ActionInvocation{
					Tool: "write", NativePathTargets: []hitl.NativePathTarget{{Edits: edits}},
				}})
				testutil.FailErr(t, "evaluate", err)
				denied, asked := edits && effect == "deny", edits && effect == "ask"
				if result.Denied != denied || len(result.MatchedRules) > 0 != (denied || asked) {
					t.Errorf("%s %s, edits=%v: %+v", effect, name, edits, result)
				}
			}
		}
	}
}

func TestStoredDenyForADelegationToolHoldsTask(t *testing.T) {
	gate := settings.NewRuleApprovalGate(approvalStoreWithRule(t, "delegate_dispatch", "deny"), settingstest.EmptySources())
	for tool, denied := range map[string]bool{"task": true, "command": false} {
		result, err := gate.Evaluate(context.Background(), hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: tool}})
		testutil.FailErr(t, "evaluate", err)
		if result.Denied != denied {
			t.Errorf("%s: %+v", tool, result)
		}
	}
}

// A new rule cannot name a retired tool. One that is stored can be saved again.
func TestNewRuleForARetiredToolIsRefused(t *testing.T) {
	ops, err := toolcontract.CommandOperations()
	testutil.FailErr(t, "command operations", err)
	all := slices.Concat(toolcontract.RetiredNames(), ops)
	slices.Sort(all)
	all = slices.Compact(all)
	for _, name := range all {
		if name == settings.ToolClassWrite {
			continue
		}
		if _, retired := toolcontract.Retired(name); !retired {
			continue
		}
		rules := []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: name, Effect: settings.ApprovalEffectDeny}}
		empty, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
		testutil.FailErr(t, "open approval store", err)
		var refusal *settings.RetiredRuleError
		if err := empty.PutGlobal(settings.ApprovalConfig{Rules: rules}); !errors.As(err, &refusal) || refusal.Tool != name {
			t.Fatalf("new approval rule for %s: %v", name, err)
		}
		if toolcontract.IsCommandOperation(name) {
			forms, _ := toolcontract.RetiredCommandForms(name)
			if !slices.Equal(refusal.Use, forms) {
				t.Errorf("new approval rule for %s suggested %v, want %v", name, refusal.Use, forms)
			}
		}
		testutil.FailErr(t, "save a stored rule for "+name, approvalStoreWithRule(t, name, "deny").PutGlobal(settings.ApprovalConfig{Rules: rules}))

		reviews := settings.ReviewConfig{ReviewPaths: []settings.ContentReviewRule{{Path: "**", Tool: name}}}
		path := filepath.Join(t.TempDir(), "review.yaml")
		store, err := settings.NewReviewStoreAt(path)
		testutil.FailErr(t, "open review store", err)
		if err := store.PutGlobal(reviews); !errors.As(err, &refusal) || refusal.Tool != name {
			t.Errorf("new review rule for %s: %v", name, err)
		}
		testutil.FailErr(t, "store released review rule", os.WriteFile(path, []byte("review_paths:\n  - path: '**'\n    tool: "+name+"\n"), 0o600))
		store, err = settings.NewReviewStoreAt(path)
		testutil.FailErr(t, "open stored review rules", err)
		testutil.FailErr(t, "save a stored review rule for "+name, store.PutGlobal(reviews))
	}
}

// Every retired tool with a successor command in the catalog is enforced by
// stored approval rules across prompts on/off, never grants via allow, does not
// hold neighbouring commands, and asks each stage in a multi-stage command.
func TestStoredRuleForEveryRetiredCommandHoldsSuccessor(t *testing.T) {
	ops, err := toolcontract.CommandOperations()
	testutil.FailErr(t, "command operations", err)
	for _, name := range ops {
		if _, retired := toolcontract.Retired(name); !retired {
			continue
		}
		forms, ok := toolcontract.RetiredCommandForms(name)
		if !ok || len(forms) == 0 {
			continue
		}
		neighbour := "cp"
		if name == "copy" {
			neighbour = "rm"
		}
		for _, effect := range []string{"deny", "ask"} {
			for _, neverAsk := range []bool{false, true} {
				body := "rules:\n  - category: tool\n    pattern: " + name + "\n    effect: " + effect + "\n"
				if neverAsk {
					body = "never_ask: true\n" + body
				}
				gate := settings.NewRuleApprovalGate(approvalStoreWithYAML(t, body), settingstest.EmptySources())
				for _, form := range forms {
					argv := strings.Fields(form)
					single := hitl.ProposedAction{Invocation: hitl.ActionInvocation{
						Tool:        "command",
						BoundStages: []toolcontract.ExecutionStage{{Argv: argv}},
					}}
					res, err := gate.Evaluate(context.Background(), single)
					testutil.FailErr(t, "evaluate "+name+"/"+form, err)
					wantDeny := effect == "deny"
					wantAsk := effect == "ask" && !neverAsk
					if res.Denied != wantDeny {
						t.Errorf("%s (%s) effect=%s neverAsk=%v: denied=%v want %v", name, form, effect, neverAsk, res.Denied, wantDeny)
					}
					if (len(res.MatchedRules) > 0) != (wantDeny || wantAsk) {
						t.Errorf("%s (%s) effect=%s neverAsk=%v: matched=%+v wantMatch=%v", name, form, effect, neverAsk, res.MatchedRules, wantDeny || wantAsk)
					}

					// Multi-stage command asks each stage for itself.
					multi := hitl.ProposedAction{Invocation: hitl.ActionInvocation{
						Tool: "command",
						BoundStages: []toolcontract.ExecutionStage{
							{Argv: []string{"echo", "hi"}},
							{Argv: argv},
						},
					}}
					multiRes, err := gate.Evaluate(context.Background(), multi)
					testutil.FailErr(t, "evaluate multi "+name+"/"+form, err)
					if multiRes.Denied != wantDeny || (len(multiRes.MatchedRules) > 0) != (wantDeny || wantAsk) {
						t.Errorf("multi %s (%s) effect=%s neverAsk=%v: %+v", name, form, effect, neverAsk, multiRes)
					}
				}

				// Neighbouring command is not held.
				other := hitl.ProposedAction{Invocation: hitl.ActionInvocation{
					Tool:        "command",
					BoundStages: []toolcontract.ExecutionStage{{Argv: []string{neighbour, "a"}}},
				}}
				otherRes, err := gate.Evaluate(context.Background(), other)
				testutil.FailErr(t, "evaluate neighbour "+neighbour, err)
				if otherRes.Denied || len(otherRes.MatchedRules) > 0 {
					t.Errorf("%s rule matched neighbouring command %s: %+v", name, neighbour, otherRes)
				}
			}
		}

		// An "allow" effect in approvals.yaml is rejected and grants nothing.
		allowPath := filepath.Join(t.TempDir(), "approvals.yaml")
		testutil.FailErr(t, "write allow rule", os.WriteFile(allowPath, []byte("rules:\n  - category: tool\n    pattern: "+name+"\n    effect: allow\n"), 0o600))
		if _, err := settings.NewApprovalStoreAt(allowPath); err == nil {
			t.Errorf("%s allow rule was accepted; want error", name)
		}
	}
}

// Saving project rules compares only against what is already stored in the
// project layer, never letting a device-layer rule smuggle a new project rule.
func TestPutProjectRetiredRuleComparesProjectLayerOnly(t *testing.T) {
	const retired = "delete"
	for _, deviceHas := range []bool{false, true} {
		for _, projectHas := range []bool{false, true} {
			t.Run(
				"device="+boolLabel(deviceHas)+"_project="+boolLabel(projectHas),
				func(t *testing.T) {
					deviceDir, projectDir := t.TempDir(), t.TempDir()
					if deviceHas {
						testutil.FailErr(t, "seed device approvals", os.WriteFile(
							filepath.Join(deviceDir, "approvals.yaml"),
							[]byte("rules:\n  - category: tool\n    pattern: "+retired+"\n    effect: deny\n"),
							0o600,
						))
						testutil.FailErr(t, "seed device review", os.WriteFile(
							filepath.Join(deviceDir, "review.yaml"),
							[]byte("review_paths:\n  - path: '**'\n    tool: "+retired+"\n"),
							0o600,
						))
					}
					if projectHas {
						testutil.FailErr(t, "mkdir project overlay", os.MkdirAll(settingsoverlay.Dir(projectDir), 0o700))
						testutil.FailErr(t, "seed project approvals", os.WriteFile(
							settingsoverlay.ProjectOverlayPath(projectDir, settingsoverlay.BasenameApprovals),
							[]byte("rules:\n  - category: tool\n    pattern: "+retired+"\n    effect: deny\n"),
							0o600,
						))
						testutil.FailErr(t, "seed project review", os.WriteFile(
							settingsoverlay.ProjectOverlayPath(projectDir, settingsoverlay.BasenameReview),
							[]byte("review_paths:\n  - path: '**'\n    tool: "+retired+"\n"),
							0o600,
						))
					}

					approvals, err := settings.NewApprovalStoreAt(filepath.Join(deviceDir, "approvals.yaml"))
					testutil.FailErr(t, "open approval store", err)
					aErr := approvals.PutProject(projectDir, settings.ApprovalConfig{
						Rules: []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: retired, Effect: settings.ApprovalEffectDeny}},
					})
					if projectHas {
						testutil.FailErr(t, "keep stored project approval rule", aErr)
					} else {
						var refusal *settings.RetiredRuleError
						if !errors.As(aErr, &refusal) || refusal.Tool != retired {
							t.Fatalf("PutProject approvals err = %v, want RetiredRuleError(%s)", aErr, retired)
						}
					}

					reviews, err := settings.NewReviewStoreAt(filepath.Join(deviceDir, "review.yaml"))
					testutil.FailErr(t, "open review store", err)
					rErr := reviews.PutProject(projectDir, settings.ReviewConfig{
						ReviewPaths: []settings.ContentReviewRule{{Path: "**", Tool: retired}},
					})
					if projectHas {
						testutil.FailErr(t, "keep stored project review rule", rErr)
					} else {
						var refusal *settings.RetiredRuleError
						if !errors.As(rErr, &refusal) || refusal.Tool != retired {
							t.Fatalf("PutProject review err = %v, want RetiredRuleError(%s)", rErr, retired)
						}
					}
				},
			)
		}
	}
}

func boolLabel(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// Each stored retired rule counts once and matches both tool name and what it
// applies to: adding a second rule for another path/effect or duplicating the
// same rule is refused.
func TestStoredRetiredRuleCountsOnceAndMatchesScope(t *testing.T) {
	// Review rules: stored edit for docs/** lets edit+docs/** be saved once,
	// but refuses edit+src/** beside it and refuses edit+docs/** twice.
	reviewPath := filepath.Join(t.TempDir(), "review.yaml")
	testutil.FailErr(t, "seed review.yaml", os.WriteFile(reviewPath, []byte("review_paths:\n  - path: 'docs/**'\n    tool: edit\n"), 0o600))
	reviews, err := settings.NewReviewStoreAt(reviewPath)
	testutil.FailErr(t, "open review store", err)
	var refusal *settings.RetiredRuleError
	if err := reviews.PutGlobal(settings.ReviewConfig{ReviewPaths: []settings.ContentReviewRule{
		{Path: "docs/**", Tool: "edit"},
		{Path: "src/**", Tool: "edit"},
	}}); !errors.As(err, &refusal) || refusal.Tool != "edit" {
		t.Fatalf("second review rule on another path = %v, want RetiredRuleError(edit)", err)
	}
	if err := reviews.PutGlobal(settings.ReviewConfig{ReviewPaths: []settings.ContentReviewRule{
		{Path: "docs/**", Tool: "edit"},
		{Path: "docs/**", Tool: "edit"},
	}}); !errors.As(err, &refusal) || refusal.Tool != "edit" {
		t.Fatalf("duplicate review rule = %v, want RetiredRuleError(edit)", err)
	}

	// Approval rules: stored deny delete lets deny delete be saved once,
	// but refuses ask delete beside it and refuses deny delete twice.
	approvals := approvalStoreWithRule(t, "delete", "deny")
	if err := approvals.PutGlobal(settings.ApprovalConfig{Rules: []settings.ApprovalRule{
		{Category: settings.ApprovalCategoryTool, Pattern: "delete", Effect: settings.ApprovalEffectDeny},
		{Category: settings.ApprovalCategoryTool, Pattern: "delete", Effect: settings.ApprovalEffectAsk},
	}}); !errors.As(err, &refusal) || refusal.Tool != "delete" {
		t.Fatalf("second approval rule with different effect = %v, want RetiredRuleError(delete)", err)
	}
	if err := approvals.PutGlobal(settings.ApprovalConfig{Rules: []settings.ApprovalRule{
		{Category: settings.ApprovalCategoryTool, Pattern: "delete", Effect: settings.ApprovalEffectDeny},
		{Category: settings.ApprovalCategoryTool, Pattern: "delete", Effect: settings.ApprovalEffectDeny},
	}}); !errors.As(err, &refusal) || refusal.Tool != "delete" {
		t.Fatalf("duplicate approval rule = %v, want RetiredRuleError(delete)", err)
	}
}

// A damaged project overlay file reports "needs repair" before retired-tool
// comparison and leaves the bytes on disk untouched.
func TestDamagedProjectOverlayReportsNeedsRepairBeforeRetiredComparison(t *testing.T) {
	projectDir := t.TempDir()
	testutil.FailErr(t, "mkdir project overlay", os.MkdirAll(settingsoverlay.Dir(projectDir), 0o700))

	damagedApprovals := []byte("rules:\n  - category: tool\n    pattern: delete\n    effect: deny\nunknown_field: [broken\n")
	approvalsPath := settingsoverlay.ProjectOverlayPath(projectDir, settingsoverlay.BasenameApprovals)
	testutil.FailErr(t, "write damaged approvals", os.WriteFile(approvalsPath, damagedApprovals, 0o600))
	approvals, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "open approval store", err)
	err = approvals.PutProject(projectDir, settings.ApprovalConfig{
		Rules: []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: "delete", Effect: settings.ApprovalEffectDeny}},
	})
	if !errors.Is(err, settings.ErrProjectApprovalsNeedRepair) {
		t.Fatalf("PutProject damaged approvals = %v, want ErrProjectApprovalsNeedRepair", err)
	}
	gotApprovals, err := os.ReadFile(approvalsPath)
	testutil.FailErr(t, "read damaged approvals", err)
	if string(gotApprovals) != string(damagedApprovals) {
		t.Fatalf("damaged approvals modified: got %q, want %q", gotApprovals, damagedApprovals)
	}

	damagedReview := []byte("review_paths:\n  - path: 'docs/**'\n    tool: edit\nunknown_field: [broken\n")
	reviewPath := settingsoverlay.ProjectOverlayPath(projectDir, settingsoverlay.BasenameReview)
	testutil.FailErr(t, "write damaged review", os.WriteFile(reviewPath, damagedReview, 0o600))
	reviews, err := settings.NewReviewStoreAt(filepath.Join(t.TempDir(), "review.yaml"))
	testutil.FailErr(t, "open review store", err)
	err = reviews.PutProject(projectDir, settings.ReviewConfig{
		ReviewPaths: []settings.ContentReviewRule{{Path: "docs/**", Tool: "edit"}},
	})
	if !errors.Is(err, settings.ErrProjectSettingsNeedRepair) {
		t.Fatalf("PutProject damaged review = %v, want ErrProjectSettingsNeedRepair", err)
	}
	gotReview, err := os.ReadFile(reviewPath)
	testutil.FailErr(t, "read damaged review", err)
	if string(gotReview) != string(damagedReview) {
		t.Fatalf("damaged review modified: got %q, want %q", gotReview, damagedReview)
	}
}

// Concurrent saves serialize compare-and-write in both stores so a writer
// cannot keep a retired rule after a racing writer removed it.
func TestConcurrentSavesSerializeRetiredRuleComparison(t *testing.T) {
	for i := 0; i < 20; i++ {
		approvals := approvalStoreWithRule(t, "delete", "deny")
		var wg sync.WaitGroup
		var removeErr, keepErr error
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			removeErr = approvals.PutGlobal(settings.ApprovalConfig{})
		}()
		go func() {
			defer wg.Done()
			<-start
			keepErr = approvals.PutGlobal(settings.ApprovalConfig{
				Rules: []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: "delete", Effect: settings.ApprovalEffectDeny}},
			})
		}()
		close(start)
		wg.Wait()
		testutil.FailErr(t, "remove approval rule", removeErr)
		stored := approvals.OverlayRules()
		if keepErr == nil {
			// Either keep ran before remove (stored empty) or keep ran against
			// stored rule (never after remove).
			if len(stored) != 0 {
				t.Fatalf("iter %d: both succeeded yet stored approval rules = %+v, want empty", i, stored)
			}
		} else {
			var refusal *settings.RetiredRuleError
			if !errors.As(keepErr, &refusal) || refusal.Tool != "delete" {
				t.Fatalf("iter %d: keep approval err = %v, want RetiredRuleError(delete)", i, keepErr)
			}
			if len(stored) != 0 {
				t.Fatalf("iter %d: refused keep left stored approval rules = %+v", i, stored)
			}
		}
	}

	for i := 0; i < 20; i++ {
		reviewPath := filepath.Join(t.TempDir(), "review.yaml")
		testutil.FailErr(t, "seed review.yaml", os.WriteFile(reviewPath, []byte("review_paths:\n  - path: 'docs/**'\n    tool: edit\n"), 0o600))
		reviews, err := settings.NewReviewStoreAt(reviewPath)
		testutil.FailErr(t, "open review store", err)
		var wg sync.WaitGroup
		var removeErr, keepErr error
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			removeErr = reviews.PutGlobal(settings.ReviewConfig{})
		}()
		go func() {
			defer wg.Done()
			<-start
			keepErr = reviews.PutGlobal(settings.ReviewConfig{
				ReviewPaths: []settings.ContentReviewRule{{Path: "docs/**", Tool: "edit"}},
			})
		}()
		close(start)
		wg.Wait()
		testutil.FailErr(t, "remove review rule", removeErr)
		stored := reviews.Get(llm.SettingsScopeGlobal, "").ReviewPaths
		hasEdit := slices.ContainsFunc(stored, func(r settings.ContentReviewRule) bool {
			return r.Tool == "edit" && r.Path == "docs/**"
		})
		if keepErr == nil {
			if hasEdit {
				t.Fatalf("iter %d: both succeeded yet stored review rules still contain edit: %+v", i, stored)
			}
		} else {
			var refusal *settings.RetiredRuleError
			if !errors.As(keepErr, &refusal) || refusal.Tool != "edit" {
				t.Fatalf("iter %d: keep review err = %v, want RetiredRuleError(edit)", i, keepErr)
			}
			if hasEdit {
				t.Fatalf("iter %d: refused keep left edit in stored review rules: %+v", i, stored)
			}
		}
	}
}
