package session

import (
	"crypto/sha256"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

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
			if out != base {
				t.Fatalf("%s without outside denials modified output: %q", tool, out)
			}
			if facts.HasCode(toolrejection.PythonPathOutsideFoldersCode) {
				t.Fatalf("%s unexpectedly raised %s", tool, toolrejection.PythonPathOutsideFoldersCode)
			}
		}
	})

	t.Run("all_three_read_routes_and_measured_advisory_bytes", func(t *testing.T) {
		cases := []struct {
			name         string
			tool         string
			reach        toolreach.Request
			outcome      api.ToolResultOutcome
			folderVars   []string
			wantRoute    string
			wantContains []string
		}{
			{
				name:       "command_route_direct_python",
				tool:       "python",
				reach:      toolreach.Offered([]string{"command", "python", "read"}).WithPrograms(func(name string) bool { return name == "cat" }),
				folderVars: []string{"repo", "scratch"},
				wantRoute:  "command",
				wantContains: []string{
					"PYTHON_PATH_OUTSIDE_FOLDERS",
					`Refused paths include "/etc/passwd", "/var/log/app.log".`,
					"Python can use $repo, $scratch.",
					"For a host file operation, use an admitted native utility in `command`. For an outside read, use `cat`.",
				},
			},
			{
				name:       "read_route_command_without_cat",
				tool:       "python",
				reach:      toolreach.Offered([]string{"command", "python", "read"}).WithPrograms(func(name string) bool { return name == "python3" }),
				folderVars: []string{"repo"},
				wantRoute:  "read",
				wantContains: []string{
					"PYTHON_PATH_OUTSIDE_FOLDERS",
					`Refused paths include "/etc/passwd", "/var/log/app.log".`,
					"Python can use $repo.",
					"For an outside read, use `read`. To work in Python, ask the person to attach the folder.",
				},
			},
			{
				name:       "attach_route_managed_command_terminal_stop",
				tool:       "command",
				reach:      toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool { return name == "python3" }),
				outcome:    api.ToolResultOutcomeError,
				folderVars: nil,
				wantRoute:  "attach",
				wantContains: []string{
					"PYTHON_PATH_OUTSIDE_FOLDERS",
					`Refused paths include "/etc/passwd", "/var/log/app.log".`,
					"Python can use its mounted folders.",
					"Ask the person to attach the folder, then use its folder variable in Python.",
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx := toolreach.WithRequest(t.Context(), tc.reach)
				raised := guidance.ToolResultFacts{Outcome: tc.outcome}.WithPythonOutsidePaths(&guidance.PythonOutsidePaths{
					Summary: &pythonruntime.OutsidePathSummary{
						Attempts: 3,
						Samples: []pythonruntime.OutsidePathSample{
							outsidePathSample("/etc/passwd"),
							outsidePathSample("/var/log/app.log"),
						},
					},
					FolderVars: tc.folderVars,
				})
				base := `{"exit_code":0}`
				out, facts := mgr.ToolPolicy.AfterTool(ctx, sess, tc.tool, map[string]any{}, base, 1, raised)
				if !facts.HasCode(toolrejection.PythonPathOutsideFoldersCode) {
					t.Fatalf("expected %s advisory, got codes=%v", toolrejection.PythonPathOutsideFoldersCode, facts.Codes)
				}
				advisory := strings.TrimPrefix(out, base)
				t.Logf("route=%s full_advisory_bytes=%d rendered=%q", tc.wantRoute, len(advisory), advisory)
				for _, want := range tc.wantContains {
					if !strings.Contains(advisory, want) {
						t.Fatalf("advisory missing %q:\n%s", want, advisory)
					}
				}
				fb := facts.FeedbackFor(toolrejection.PythonPathOutsideFoldersCode)
				if fb.Details["python_outside_read_route"] != tc.wantRoute {
					t.Fatalf("read_route detail = %v, want %q", fb.Details["python_outside_read_route"], tc.wantRoute)
				}
				if _, leaked := fb.Details["python_outside_paths_display"]; leaked {
					t.Fatalf("display string should not be duplicated into feedback details: %+v", fb.Details)
				}
			})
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
		out, facts := mgr.ToolPolicy.AfterTool(ctx, sess, "command", map[string]any{"command": "python3 a.py && python3 b.py"}, base, 1, raised)
		if !facts.HasCode(toolrejection.PythonPathOutsideFoldersCode) {
			t.Fatalf("expected %s advisory", toolrejection.PythonPathOutsideFoldersCode)
		}
		if !strings.Contains(out, `Refused paths include "/etc/hosts", "/var/a.log", "/opt/b.txt".`) {
			t.Fatalf("aggregated paths missing or out of order:\n%s", out)
		}
		fb := facts.FeedbackFor(toolrejection.PythonPathOutsideFoldersCode)
		if got, ok := fb.Details["python_outside_attempts"].(int64); !ok || got != 4 {
			t.Fatalf("aggregated attempts = %#v, want int64(4)", fb.Details["python_outside_attempts"])
		}
	})
}
