package session

import (
	"context"
	"crypto/sha256"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/session/promptsource"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestACOP01WriteLegGitWarningAnnotatesTheCommand(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "sess-write-leg-git"}
	const output = `{"status":128}`
	for _, offered := range []bool{true, false} {
		names := []string{"command"}
		if offered {
			names = append(names, "source_history")
		}
		ctx := toolreach.WithRequest(context.Background(), toolreach.Offered(names))
		raised := guidance.ToolResultFacts{}.WithFeedback(policycode.GitNoRepositoryOnWriteLeg, nil, nil)
		out, facts := mgr.ToolPolicy.AfterTool(ctx, sess, "command", map[string]any{"command": "git status"}, output, 1, raised)
		out += facts.HostNote
		if !facts.HasCode(policycode.GitNoRepositoryOnWriteLeg) || !facts.Succeeded() {
			t.Fatalf("facts = %+v, want the warning on a result that still succeeded", facts)
		}
		if strings.Contains(out, "`source_history(") != offered {
			t.Fatalf("offered=%v, warning:\n%s", offered, out)
		}
	}
	if plain := mgr.ToolPolicy.AfterToolMessage(context.Background(), sess, "command", map[string]any{"command": "git status"}, output, 1, guidance.ToolResultFacts{}); plain != output {
		t.Fatalf("a call with no miss was annotated: %q", plain)
	}
}

func TestGrepStoppedFilesWarnsOnACompletedCommand(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "sess-grep-stopped"}
	const output = `{"status":2}`
	raised := guidance.ToolResultFacts{}.WithFeedback(policycode.GrepStoppedFiles, map[string]any{
		"grep_input_path": "b.txt", "grep_stop_line": 2, "grep_record_bytes": int64(200001), "grep_stop_resource": "regex_work_steps",
		"grep_stop_memory": false, "grep_lines_emitted_before_stop": 1, "grep_pattern_literal": false, "grep_stopped_count": 1,
		"grep_stopped_inputs": []string{"b.txt:2"}, "grep_searched_files": 3, "grep_matched_files": 3,
	}, nil)
	out, facts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "command", map[string]any{"command": "grep -r x ."}, output, 1, raised)
	out += facts.HostNote
	if !facts.HasCode(policycode.GrepStoppedFiles) || out == output {
		t.Fatalf("facts = %+v, out = %q", facts, out)
	}
}

func TestAWorkerInANewChatWarnsOnItsInstruction(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "sess-new-chat"}
	const output = `{"worker":"scout","outcome":"started"}`
	args := map[string]any{"worker": "scout", "instructions": "Map the lexer"}
	raised := guidance.ToolResultFacts{}.WithFeedback(policycode.WorkerStartedInNewChat, map[string]any{"worker": "scout", "unseen_rounds": int64(1)}, nil)
	out, facts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "instruct_worker", args, output, 1, raised)
	out += facts.HostNote
	if !facts.HasCode(policycode.WorkerStartedInNewChat) || out == output {
		t.Fatalf("facts = %+v, out = %q", facts, out)
	}
	cleanOut, cleanFacts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "instruct_worker", args, output, 1, guidance.ToolResultFacts{})
	cleanOut += cleanFacts.HostNote
	if cleanFacts.HasCode(policycode.WorkerStartedInNewChat) || cleanOut != output {
		t.Fatalf("a worker that kept its chat: facts = %+v, out = %q", cleanFacts, cleanOut)
	}
}

func TestARelatedCheckNamesTheRowItDidNotDecide(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "sess-related-check"}
	const output = `{"status":0}`
	args := map[string]any{"command": "cd pkg && go test ./... | verify p1"}
	raised := guidance.ToolResultFacts{}.WithFeedback(policycode.VerifyRunRelated, map[string]any{"check_row": "p1"}, nil)
	out, facts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "command", args, output, 1, raised)
	if out += facts.HostNote; !facts.HasCode(policycode.VerifyRunRelated) || out == output {
		t.Fatalf("facts = %+v, out = %q", facts, out)
	}
}

func TestDatabaseLimitedFilesWarnsOnACompletedCommand(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "sess-database-limited"}
	const output = `{"status":3}`
	raised := guidance.ToolResultFacts{}.WithFeedback(policycode.CommandDatabaseLimitedFiles, map[string]any{
		"database_limited_files": int64(3), "database_limited_prefix": true,
	}, nil)
	out, facts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "command", map[string]any{"command": "sqlite3 db 'SELECT 1'"}, output, 1, raised)
	out += facts.HostNote
	if !facts.HasCode(policycode.CommandDatabaseLimitedFiles) || out == output {
		t.Fatalf("prefix-addressable: facts = %+v, out = %q", facts, out)
	}
	mixed := guidance.ToolResultFacts{}.WithFeedback(policycode.CommandDatabaseLimitedFiles, map[string]any{
		"database_limited_files": int64(9), "database_limited_prefix": false,
	}, nil)
	mixedOut, mixedFacts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "command", map[string]any{"command": "sqlite3 db 'SELECT 1'"}, output, 1, mixed)
	mixedOut += mixedFacts.HostNote
	if mixedFacts.HasCode(policycode.CommandDatabaseLimitedFiles) || mixedOut != output {
		t.Fatalf("mixed unscoped: facts = %+v, out = %q", mixedFacts, mixedOut)
	}
}

func TestLostVersionWarnsAfterAFailedProgram(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "sess-lost-version"}
	const output = `{"exit_code":1}`
	const versionPath = "@output/versions/v-old/app/src/a.go"
	raised := guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeError}.WithLostVersion(&guidance.LostVersion{Path: "src/a.go", VersionPath: versionPath})
	for _, tool := range []string{"python", "command"} {
		out, facts := mgr.ToolPolicy.AfterTool(t.Context(), sess, tool, map[string]any{}, output, 1, raised)
		out += facts.HostNote
		details := facts.FeedbackFor(policycode.VersionFileNotRetained).Details
		if out == output || details["version_path"] != versionPath || details["version_not_retained"] != true {
			t.Fatalf("%s: facts = %+v, out = %q", tool, facts, out)
		}
	}
}

func TestAnUnfinishedStashSaysHowToBringBackALostEntry(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	for _, unobserved := range []bool{false, true} {
		sess := &api.Session{ID: "sess-stash-unfinished"}
		const output, restore = `{"status":1}`, "external -- git stash store 1f7a7a472abf3dd9643fd615f6da379c4acb3e3a"
		raised := guidance.ToolResultFacts{}.WithFeedback(policycode.GitStashUnfinished, map[string]any{
			"git_stash_unfinished": true, "git_stash_drop": true, "git_stash_unobserved": unobserved, "git_stash_restore": []string{restore},
		}, nil)
		out, facts := mgr.ToolPolicy.AfterTool(t.Context(), sess, "command", map[string]any{"command": "git stash drop"}, output, 1, raised)
		out += facts.HostNote
		if !facts.HasCode(policycode.GitStashUnfinished) || !strings.Contains(out, restore) {
			t.Fatalf("facts = %+v, out = %q", facts, out)
		}
	}
}

func outsidePathSample(p string) pythonruntime.OutsidePathSample {
	return pythonruntime.OutsidePathSample{Path: p, PathID: sha256.Sum256([]byte(p))}
}

func TestPythonOutsidePathsPostInvokeOARDelivery(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "sess-outside-paths"}

	t.Run("clean_python_and_ordinary_command_emit_nothing", func(t *testing.T) {
		ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command", "python", "read"}).WithPrograms(func(name string) bool {
			return name == "cat"
		}))
		base := `{"exit_code":0,"stdout":"ok\n"}`
		for _, tool := range []string{"python", "command"} {
			out, facts := mgr.ToolPolicy.AfterTool(ctx, sess, tool, map[string]any{}, base, 1, guidance.ToolResultFacts{})
			out += facts.HostNote
			if out != base {
				t.Fatalf("%s without outside denials modified output: %q", tool, out)
			}
			if facts.HasCode(policycode.PythonPathOutsideFolders) {
				t.Fatalf("%s unexpectedly raised %s", tool, policycode.PythonPathOutsideFolders)
			}
		}
	})

	t.Run("all_three_read_routes_and_measured_advisory_bytes", func(t *testing.T) {
		// Only tool reach varies across routes.
		cases := []struct {
			name      string
			reach     toolreach.Request
			wantRoute string
		}{
			{
				name:      "command_route",
				reach:     toolreach.Offered([]string{"command", "python", "read"}).WithPrograms(func(name string) bool { return name == "cat" }),
				wantRoute: "command",
			},
			{
				name:      "read_route",
				reach:     toolreach.Offered([]string{"command", "python", "read"}).WithPrograms(func(name string) bool { return name == "python3" }),
				wantRoute: "read",
			},
			{
				name:      "attach_route",
				reach:     toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool { return name == "python3" }),
				wantRoute: "attach",
			},
		}

		renderedByRoute := make(map[string]string, len(cases))
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx := toolreach.WithRequest(t.Context(), tc.reach)
				raised := guidance.ToolResultFacts{}.WithPythonOutsidePaths(&guidance.PythonOutsidePaths{
					Summary: &pythonruntime.OutsidePathSummary{
						Attempts: 3,
						Samples: []pythonruntime.OutsidePathSample{
							outsidePathSample("/etc/passwd"),
							outsidePathSample("/var/log/app.log"),
						},
					},
					FolderVars: []string{"repo", "scratch"},
				})
				base := `{"exit_code":0}`
				out, facts := mgr.ToolPolicy.AfterTool(ctx, sess, "python", map[string]any{}, base, 1, raised)
				out += facts.HostNote
				if !facts.HasCode(policycode.PythonPathOutsideFolders) {
					t.Fatalf("expected %s advisory, got codes=%v", policycode.PythonPathOutsideFolders, facts.Codes)
				}
				if !strings.HasPrefix(out, base) {
					t.Fatalf("primary output prefix was altered")
				}
				advisory := strings.TrimPrefix(out, base)
				if len(advisory) == 0 {
					t.Fatal("expected non-empty post-invoke advisory")
				}
				t.Logf("route=%s full_advisory_bytes=%d", tc.wantRoute, len(advisory))
				renderedByRoute[tc.wantRoute] = advisory

				fb := facts.FeedbackFor(policycode.PythonPathOutsideFolders)
				if fb.Details["python_outside_read_route"] != tc.wantRoute {
					t.Fatalf("read_route detail = %v, want %q", fb.Details["python_outside_read_route"], tc.wantRoute)
				}
				if got, ok := fb.Details["python_outside_attempts"].(int64); !ok || got != 3 {
					t.Fatalf("attempts detail = %#v, want int64(3)", fb.Details["python_outside_attempts"])
				}
				if _, leaked := fb.Details["python_outside_paths_display"]; leaked {
					t.Fatalf("display string should not be duplicated into feedback details: %+v", fb.Details)
				}
			})
		}
		if renderedByRoute["command"] == renderedByRoute["read"] ||
			renderedByRoute["read"] == renderedByRoute["attach"] ||
			renderedByRoute["command"] == renderedByRoute["attach"] {
			t.Fatal("distinct read routes must produce distinct rendered advisories")
		}
	})

	t.Run("managed_command_terminal_stop_with_empty_folders", func(t *testing.T) {
		ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool { return name == "python3" }))
		raised := guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeError}.WithPythonOutsidePaths(&guidance.PythonOutsidePaths{
			Summary: &pythonruntime.OutsidePathSummary{
				Attempts: 1,
				Samples:  []pythonruntime.OutsidePathSample{outsidePathSample("/etc/passwd")},
			},
			FolderVars: nil,
		})
		base := `{"exit_code":1}`
		out, facts := mgr.ToolPolicy.AfterTool(ctx, sess, "command", map[string]any{"command": "pytest -q test_a.py"}, base, 1, raised)
		out += facts.HostNote
		if !facts.HasCode(policycode.PythonPathOutsideFolders) {
			t.Fatalf("expected %s advisory on managed terminal stop", policycode.PythonPathOutsideFolders)
		}
		if !strings.HasPrefix(out, base) || len(out) <= len(base) {
			t.Fatal("expected primary output followed by rendered advisory")
		}
		fb := facts.FeedbackFor(policycode.PythonPathOutsideFolders)
		if fb.Details["python_outside_read_route"] != "attach" {
			t.Fatalf("read_route detail = %v, want attach", fb.Details["python_outside_read_route"])
		}
	})

	t.Run("managed_command_aggregates_multiple_runs_in_order", func(t *testing.T) {
		ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool { return name == "cat" }))
		first := &guidance.PythonOutsidePaths{
			Summary: &pythonruntime.OutsidePathSummary{
				Attempts: 2,
				Samples: []pythonruntime.OutsidePathSample{
					outsidePathSample("/etc/hosts"),
					outsidePathSample("/var/a.log"),
				},
			},
			FolderVars: []string{"api", "web"},
		}
		second := &guidance.PythonOutsidePaths{
			Summary: &pythonruntime.OutsidePathSummary{
				Attempts: 2,
				Samples: []pythonruntime.OutsidePathSample{
					outsidePathSample("/var/a.log"),
					outsidePathSample("/opt/b.txt"),
				},
			},
			FolderVars: []string{"api", "web"},
		}
		raised := guidance.ToolResultFacts{}.WithPythonOutsidePaths(first).WithPythonOutsidePaths(second)
		base := `{"exit_code":0}`
		out, facts := mgr.ToolPolicy.AfterTool(ctx, sess, "command", map[string]any{"command": "pytest -q test_a.py && pytest -q test_b.py"}, base, 1, raised)
		out += facts.HostNote
		if !facts.HasCode(policycode.PythonPathOutsideFolders) {
			t.Fatalf("expected %s advisory", policycode.PythonPathOutsideFolders)
		}
		if !strings.HasPrefix(out, base) || len(out) <= len(base) {
			t.Fatal("expected primary output followed by rendered advisory")
		}
		fb := facts.FeedbackFor(policycode.PythonPathOutsideFolders)
		if got, ok := fb.Details["python_outside_attempts"].(int64); !ok || got != 4 {
			t.Fatalf("aggregated attempts = %#v, want int64(4)", fb.Details["python_outside_attempts"])
		}
	})
}

func TestPublicationAndCredentialPolicyReplacement(t *testing.T) {
	outside := policycode.PythonPathOutsideFolders
	refs := policycode.SecretReferenceNotResolved
	literal := policycode.WeakCredentialLiteral
	const original = "original tool result"
	for _, tc := range []struct {
		name, block string
		want        []policycode.Code
	}{
		{"inline", "", []policycode.Code{outside, refs, literal}},
		{"post", outside.String(), []policycode.Code{outside}},
		{"publication", refs.String(), []policycode.Code{refs}},
		{"assignment", literal.String(), []policycode.Code{literal}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, _ := newWeakSecretMintGuidanceManager(t)
			if tc.block != "" {
				rule, ok := mgr.ToolPolicy.Pipeline.Rules().Get(tc.block)
				if !ok {
					t.Fatalf("missing policy %s", tc.block)
				}
				rule.Effect = oarcore.EffectBlock
			}
			sess := &api.Session{ID: "publication-" + tc.name}
			args := map[string]any{"command": "htpasswd -b user password"}
			raised := guidance.ToolResultFacts{}.WithPythonOutsidePaths(&guidance.PythonOutsidePaths{
				Summary:    &pythonruntime.OutsidePathSummary{Attempts: 1, Samples: []pythonruntime.OutsidePathSample{outsidePathSample("/private")}},
				FolderVars: []string{"project"},
			}).WithPythonReferencePlaces(guidance.PythonReferencePlaces{ExecutionID: "run", Places: []pythonruntime.ReferencePlace{{Kind: "stdout", Count: 2}}})
			out, facts := mgr.ToolPolicy.AfterTool(t.Context(), sess, "command", args, original, 1, raised)
			out += facts.HostNote
			if !slices.Equal(facts.Codes, tc.want) || !slices.Equal(facts.Rendered, tc.want) || len(facts.Feedback) != len(tc.want) {
				t.Fatalf("delivered codes=%v rendered=%v feedback=%d", facts.Codes, facts.Rendered, len(facts.Feedback))
			}
			blocked := tc.block != ""
			if facts.ContentReplaced != blocked || facts.Succeeded() == blocked || strings.Contains(out, original) == blocked {
				t.Fatalf("replacement=%v outcome=%v", facts.ContentReplaced, facts.Outcome)
			}
			for _, code := range []policycode.Code{outside, refs, literal} {
				if strings.Contains(out, code.String()) != slices.Contains(tc.want, code) {
					t.Errorf("inconsistent delivery of %s", code)
				}
			}
		})
	}
}

func TestReplacingPostToolPolicySupersedesRaisedBannersAtEnrichment(t *testing.T) {
	outside := policycode.PythonPathOutsideFolders
	raisedCode := policycode.CommandNotFound
	const original = "original tool result"
	outsidePaths := &guidance.PythonOutsidePaths{
		Summary:    &pythonruntime.OutsidePathSummary{Attempts: 1, Samples: []pythonruntime.OutsidePathSample{outsidePathSample("/private")}},
		FolderVars: []string{"project"},
	}
	for _, tc := range []struct {
		name      string
		effect    oarcore.Effect
		wantCodes []policycode.Code
	}{
		{"warning keeps raised banners", "", []policycode.Code{raisedCode, outside}},
		{"replacement keeps only its own banners", oarcore.EffectBlock, []policycode.Code{outside}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, _ := newWeakSecretMintGuidanceManager(t)
			if tc.effect != "" {
				rule, ok := mgr.ToolPolicy.Pipeline.Rules().Get(outside.String())
				if !ok {
					t.Fatalf("missing policy %s", outside)
				}
				rule.Effect = tc.effect
			}
			results := &promptsource.ToolResults{Policy: mgr.ToolPolicy}
			raised := guidance.ToolResultFacts{}.
				WithOutcome(api.ToolResultOutcomeCompleted).
				WithFeedback(raisedCode, nil, nil).
				WithRendered(raisedCode).
				WithPythonOutsidePaths(outsidePaths)
			sess := &api.Session{ID: "enrichment-" + strings.ReplaceAll(tc.name, " ", "-")}
			out, facts := results.EnrichTool(t.Context(), sess, "python", map[string]any{}, original, raised, nil, 1)
			out += facts.HostNote
			if !slices.Equal(facts.Codes, tc.wantCodes) || !slices.Equal(facts.Rendered, tc.wantCodes) || len(facts.Feedback) != len(tc.wantCodes) {
				t.Fatalf("codes=%v rendered=%v feedback=%d, want %v", facts.Codes, facts.Rendered, len(facts.Feedback), tc.wantCodes)
			}
			replaced := tc.effect != ""
			if facts.ContentReplaced != replaced || strings.Contains(out, original) == replaced {
				t.Fatalf("replaced=%v output:\n%s", facts.ContentReplaced, out)
			}
		})
	}
}
