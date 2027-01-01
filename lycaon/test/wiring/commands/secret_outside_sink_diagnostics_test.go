package commands

import (
	"maps"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/wiring"
)

func TestSecretOutsideSinkDiagnostics_Card02(t *testing.T) {
	t.Run("echo_names_builtin_and_omits_external_env_form", func(t *testing.T) {
		res := runSecretUseSteps(t, func(ref, _ string) []wiring.CitableStep {
			return []wiring.CitableStep{{
				Tool: "command",
				Args: map[string]any{"command": "echo " + ref},
			}}
		})
		if len(res.toolText) != 1 || !strings.Contains(res.toolText[0], "SECRET_REFERENCE_OUTSIDE_SINK") {
			t.Fatalf("expected SECRET_REFERENCE_OUTSIDE_SINK, got %q", res.toolText)
		}
		text := res.toolText[0]
		if !strings.Contains(text, "echo") || !strings.Contains(text, "does not consume secrets") {
			t.Fatalf("expected echo and non-consuming message, got %q", text)
		}
		if strings.Contains(text, "KEY='<reference>' ./program") {
			t.Fatalf("echo refusal must not offer external process env form: %q", text)
		}
	})

	t.Run("heredoc_names_heredoc_and_offers_file_edit_forms", func(t *testing.T) {
		res := runSecretUseSteps(t, func(ref, _ string) []wiring.CitableStep {
			return []wiring.CitableStep{{
				Tool: "command",
				Args: map[string]any{"command": "cat <<EOF | tee out.txt\nPASS=" + ref + "\nEOF"},
			}}
		})
		if len(res.toolText) != 1 || !strings.Contains(res.toolText[0], "SECRET_REFERENCE_OUTSIDE_SINK") {
			t.Fatalf("expected SECRET_REFERENCE_OUTSIDE_SINK, got %q", res.toolText)
		}
		text := res.toolText[0]
		if !strings.Contains(text, "here-document") {
			t.Fatalf("expected here-document in refusal, got %q", text)
		}
		if !strings.Contains(text, "edit --path FILE") {
			t.Fatalf("expected file-edit form in refusal, got %q", text)
		}
	})

	t.Run("curl_output_path_names_option_and_sink_options", func(t *testing.T) {
		res := runSecretUseSteps(t, func(ref, target string) []wiring.CitableStep {
			return []wiring.CitableStep{{
				Tool: "command",
				Args: map[string]any{"command": "curl -s -o " + ref + " " + target + "/"},
			}}
		})
		if len(res.seen) != 0 {
			t.Fatalf("expected 0 requests, got %d", len(res.seen))
		}
		if len(res.toolText) != 1 || !strings.Contains(res.toolText[0], "SECRET_REFERENCE_OUTSIDE_SINK") {
			t.Fatalf("expected SECRET_REFERENCE_OUTSIDE_SINK, got %q", res.toolText)
		}
		text := res.toolText[0]
		if !strings.Contains(text, "-o") || !strings.Contains(text, "path argument") || !strings.Contains(text, "-u") {
			t.Fatalf("expected -o path argument and curl value sinks (-u), got %q", text)
		}
	})

	t.Run("program_with_good_curl_and_bad_echo_says_other_references_resolve", func(t *testing.T) {
		res := runSecretUseSteps(t, func(ref, target string) []wiring.CitableStep {
			return []wiring.CitableStep{{
				Tool: "command",
				Args: map[string]any{"command": "echo " + ref + " && curl -s -u admin:" + ref + " " + target + "/"},
			}}
		})
		if len(res.seen) != 0 {
			t.Fatalf("expected 0 requests when echo refuses first, got %d", len(res.seen))
		}
		if len(res.toolText) != 1 || !strings.Contains(res.toolText[0], "SECRET_REFERENCE_OUTSIDE_SINK") {
			t.Fatalf("expected SECRET_REFERENCE_OUTSIDE_SINK, got %q", res.toolText)
		}
		text := res.toolText[0]
		if !strings.Contains(text, "echo") || !strings.Contains(text, "resolve normally and can stay in place") {
			t.Fatalf("expected refusal naming echo and stating other references resolve, got %q", text)
		}
	})

	t.Run("curl_both_option_orders_blame_only_o_and_affirm_good_u", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			cmd  func(ref, target string) string
		}{
			{"u_then_o", func(ref, target string) string { return "curl -s -u admin:" + ref + " -o " + ref + " " + target + "/" }},
			{"o_then_u", func(ref, target string) string { return "curl -s -o " + ref + " -u admin:" + ref + " " + target + "/" }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := runSecretUseSteps(t, func(ref, target string) []wiring.CitableStep {
					return []wiring.CitableStep{{Tool: "command", Args: map[string]any{"command": tc.cmd(ref, target)}}}
				})
				if len(res.seen) != 0 {
					t.Fatalf("expected 0 requests, got %d", len(res.seen))
				}
				if len(res.toolText) != 1 || !strings.Contains(res.toolText[0], "SECRET_REFERENCE_OUTSIDE_SINK") {
					t.Fatalf("expected SECRET_REFERENCE_OUTSIDE_SINK, got %q", res.toolText)
				}
				text := res.toolText[0]
				if !strings.Contains(text, "-o") || !strings.Contains(text, "path argument") {
					t.Fatalf("expected -o path argument, got %q", text)
				}
				if !strings.Contains(text, "resolve normally and can stay in place") {
					t.Fatalf("expected affirmation of good -u sink, got %q", text)
				}
				if !strings.Contains(text, "curl -u") && !strings.Contains(text, "-u") {
					t.Fatalf("expected offered curl sink alternative, got %q", text)
				}
				if !strings.Contains(text, "line 1") && !strings.Contains(text, "1:") {
					t.Fatalf("expected source span in mixed sink/non-sink refusal, got %q", text)
				}
			})
		}
	})

	t.Run("echo_then_bad_curl_o_omits_good_reference_assurance", func(t *testing.T) {
		res := runSecretUseSteps(t, func(ref, target string) []wiring.CitableStep {
			return []wiring.CitableStep{{
				Tool: "command",
				Args: map[string]any{"command": "echo " + ref + " && curl -s -o " + ref + " " + target + "/"},
			}}
		})
		if len(res.toolText) != 1 || !strings.Contains(res.toolText[0], "SECRET_REFERENCE_OUTSIDE_SINK") {
			t.Fatalf("expected SECRET_REFERENCE_OUTSIDE_SINK, got %q", res.toolText)
		}
		if strings.Contains(res.toolText[0], "resolve normally and can stay in place") {
			t.Fatalf("must not affirm non-sink curl -o as resolving: %q", res.toolText[0])
		}
	})

	t.Run("redirect_target_refused_without_writing_file", func(t *testing.T) {
		res := runSecretUseSteps(t, func(ref, _ string) []wiring.CitableStep {
			return []wiring.CitableStep{{
				Tool: "command",
				Args: map[string]any{"command": "echo hi > " + ref},
			}}
		})
		if len(res.toolText) != 1 || !strings.Contains(res.toolText[0], "SECRET_REFERENCE_OUTSIDE_SINK") {
			t.Fatalf("expected SECRET_REFERENCE_OUTSIDE_SINK, got %q", res.toolText)
		}
		if !strings.Contains(res.toolText[0], "redirect target") {
			t.Fatalf("expected redirect target in refusal, got %q", res.toolText[0])
		}
		if !maps.Equal(res.beforeDir, res.afterDir) {
			t.Fatalf("refused redirect mutated project dir: before=%v after=%v", res.beforeDir, res.afterDir)
		}

		// Allowed control: a plain redirect writes the target file in the project folder.
		allowed := runSecretUseSteps(t, func(_, _ string) []wiring.CitableStep {
			return []wiring.CitableStep{{
				Tool: "command",
				Args: map[string]any{"command": "echo hi > allowed.txt"},
			}}
		})
		if got, ok := allowed.afterDir["file:allowed.txt"]; !ok || got != "hi\n" {
			t.Fatalf("allowed redirect did not write allowed.txt: after=%v", allowed.afterDir)
		}
	})

	t.Run("external_process_executable_outside_sink_rejected", func(t *testing.T) {
		res := runSecretUseSteps(t, func(ref, _ string) []wiring.CitableStep {
			return []wiring.CitableStep{{
				Tool: "command",
				Args: map[string]any{"command": "external -- ./" + ref},
			}}
		})
		if len(res.toolText) != 1 || !strings.Contains(res.toolText[0], "SECRET_REFERENCE_OUTSIDE_SINK") {
			t.Fatalf("expected SECRET_REFERENCE_OUTSIDE_SINK for external executable, got %q", res.toolText)
		}
		text := res.toolText[0]
		if !strings.Contains(text, "KEY=") {
			t.Fatalf("expected env-assignment alternative for external command, got %q", text)
		}
	})
}
