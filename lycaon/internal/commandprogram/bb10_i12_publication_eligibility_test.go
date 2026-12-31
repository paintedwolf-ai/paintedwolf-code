package commandprogram

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
)

// TestBB10I12PublicationFollowsProducerEligibility verifies BB10 I12 across
// direct, grouped, and nested producers with replace (>) and append (>>)
// destinations, both pipe-status policies, cancellation, typed refusal, early
// consumer closure, and an eligible control with identical stdout and status.
func TestBB10I12PublicationFollowsProducerEligibility(t *testing.T) {
	forms := []struct {
		name string
		wrap func(producer, op string) string
	}{
		{"direct", func(producer, op string) string { return producer + " " + op + " out" }},
		{"grouped", func(producer, op string) string { return "{ " + producer + "; } " + op + " out" }},
		{"nested", func(producer, op string) string { return "(" + producer + ") " + op + " out" }},
	}

	t.Run("complete_production_publishes_replace_and_append", func(t *testing.T) {
		for _, form := range forms {
			for _, op := range []string{">", ">>"} {
				t.Run(form.name+"_"+op, func(t *testing.T) {
					f := newEvalFixture(t)
					f.publication.published = map[string]string{"out": "seed\n"}
					script := "echo early > prior; " + form.wrap("echo fresh | cat", op)
					out, err := f.run(t, t.Context(), script)
					if err != nil || out.Stop != nil || out.Status != 0 {
						t.Fatalf("outcome=%+v err=%v", out, err)
					}
					want := "fresh\n"
					if op == ">>" {
						want = "seed\nfresh\n"
					}
					if f.publication.published["out"] != want || f.publication.published["prior"] != "early\n" {
						t.Fatalf("published=%v, want out=%q prior=early\\n", f.publication.published, want)
					}
					if slices.Contains(f.publication.abandoned, "out") {
						t.Fatalf("eligible destination abandoned: %v", f.publication.abandoned)
					}
				})
			}
		}
	})

	t.Run("failed_upstream_blocks_publication_under_both_pipefail_policies", func(t *testing.T) {
		for _, policy := range []struct {
			name, prefix string
		}{
			{"default_pipe_policy", ""},
			{"pipefail_enabled", "set -o pipefail; "},
		} {
			for _, form := range forms {
				for _, op := range []string{">", ">>"} {
					t.Run(policy.name+"_"+form.name+"_"+op, func(t *testing.T) {
						f := newEvalFixture(t)
						f.publication.published = map[string]string{"out": "seed\n"}
						script := policy.prefix + "echo early > prior; " + form.wrap("fail 1 | cat", op)
						out, err := f.run(t, t.Context(), script)
						if err != nil || out.Stop != nil || out.Status != 1 {
							t.Fatalf("outcome=%+v err=%v, want status 1 without stop", out, err)
						}
						if f.publication.published["out"] != "seed\n" {
							t.Fatalf("out=%q, want preserved seed\\n", f.publication.published["out"])
						}
						if f.publication.published["prior"] != "early\n" {
							t.Fatalf("earlier committed effect lost: %v", f.publication.published)
						}
						if !slices.Contains(f.publication.abandoned, "out") {
							t.Fatalf("ineligible destination not abandoned: %v", f.publication.abandoned)
						}
						var pipeIneligible bool
						for _, child := range out.Children {
							if child.Command == "|" && !child.Result.PublicationEligible {
								pipeIneligible = true
							}
						}
						if !pipeIneligible {
							t.Fatalf("expected ineligible pipeline settlement in %+v", out.Children)
						}
					})
				}
			}
		}
	})

	t.Run("valid_early_consumer_closure_publishes", func(t *testing.T) {
		for _, op := range []string{">", ">>"} {
			t.Run("replace_or_append_"+op, func(t *testing.T) {
				f := newEvalFixture(t)
				f.publication.published = map[string]string{"out": "seed\n"}
				script := "cat <<EOF | head -n 1 " + op + " out\none\ntwo\nthree\nEOF\n"
				out, err := f.run(t, t.Context(), script)
				if err != nil || out.Stop != nil || out.Status != 0 {
					t.Fatalf("outcome=%+v err=%v", out, err)
				}
				want := "one\n"
				if op == ">>" {
					want = "seed\none\n"
				}
				if f.publication.published["out"] != want {
					t.Fatalf("out=%q, want %q", f.publication.published["out"], want)
				}
				if len(f.publication.abandoned) != 0 {
					t.Fatalf("unexpected abandoned destinations: %v", f.publication.abandoned)
				}
			})
		}
	})

	t.Run("cancellation_and_typed_refusal_block_publication_and_preserve_prior", func(t *testing.T) {
		t.Run("canceled_producer", func(t *testing.T) {
			f := newEvalFixture(t)
			f.publication.published = map[string]string{"out": "seed\n"}
			f.log.started = make(chan string, 8)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			var out ProgramOutcome
			var runErr error
			go func() {
				defer close(done)
				out, runErr = f.run(t, ctx, "echo early > prior; { sleep 10 | cat; } > out")
			}()
			for seen := 0; seen < 3; seen++ {
				<-f.log.started
			}
			cancel()
			<-done
			if !errors.Is(runErr, context.Canceled) || out.Stop == nil || out.Stop.Kind != StopInterrupted {
				t.Fatalf("expected cancellation stop, got outcome=%+v err=%v", out, runErr)
			}
			if f.publication.published["out"] != "seed\n" {
				t.Fatalf("canceled producer published out=%q (outcome=%+v)", f.publication.published["out"], out)
			}
			if f.publication.published["prior"] != "early\n" {
				t.Fatalf("earlier committed effect lost on cancel: %v", f.publication.published)
			}
		})

		t.Run("typed_refusal_producer", func(t *testing.T) {
			f := newEvalFixture(t)
			f.publication.published = map[string]string{"out": "seed\n"}
			out, err := f.run(t, t.Context(), "echo early > prior; { cat --unknown-i12-flag | cat; } > out")
			var argvErr *ArgvError
			if !errors.As(err, &argvErr) || argvErr.Code != policycode.CommandOptionUnsupported || out.Stop == nil {
				t.Fatalf("expected typed option refusal, got outcome=%+v err=%v", out, err)
			}
			if f.publication.published["out"] != "seed\n" {
				t.Fatalf("refused producer mutated out=%q", f.publication.published["out"])
			}
			if f.publication.published["prior"] != "early\n" {
				t.Fatalf("earlier committed effect lost: %v", f.publication.published)
			}
		})
	})

	t.Run("eligible_control_matches_visible_stdout_and_status_but_differs_in_eligibility", assertI12SameVisibleStatus)
}

func assertI12SameVisibleStatus(t *testing.T) {
	t.Helper()
	// Both commands exit 1 with empty visible stdout, yet the comparison
	// pipeline (echo alpha | grep zzz) is publication-eligible while
	// (fail 1 | cat) is ineligible: the oracle must inspect eligibility.
	eligibleFix := newEvalFixture(t)
	eligibleFix.publication.published = map[string]string{"out": "seed\n"}
	eligibleOut, err := eligibleFix.run(t, t.Context(), "echo alpha | grep zzz > out")
	if err != nil || eligibleOut.Stop != nil || eligibleOut.Status != 1 {
		t.Fatalf("eligible control: outcome=%+v err=%v", eligibleOut, err)
	}

	ineligibleFix := newEvalFixture(t)
	ineligibleFix.publication.published = map[string]string{"out": "seed\n"}
	ineligibleOut, err := ineligibleFix.run(t, t.Context(), "fail 1 | cat > out")
	if err != nil || ineligibleOut.Stop != nil || ineligibleOut.Status != 1 {
		t.Fatalf("ineligible case: outcome=%+v err=%v", ineligibleOut, err)
	}

	if eligibleFix.stdout.String() != ineligibleFix.stdout.String() || eligibleOut.Status != ineligibleOut.Status {
		t.Fatalf("control mismatch: stdout=(%q,%q) status=(%d,%d)",
			eligibleFix.stdout.String(), ineligibleFix.stdout.String(), eligibleOut.Status, ineligibleOut.Status)
	}
	if val, ok := eligibleFix.publication.published["out"]; !ok || val != "" || slices.Contains(eligibleFix.publication.abandoned, "out") {
		t.Fatalf("eligible control did not publish empty result: pub=%v abandoned=%v", eligibleFix.publication.published, eligibleFix.publication.abandoned)
	}
	if ineligibleFix.publication.published["out"] != "seed\n" || !slices.Contains(ineligibleFix.publication.abandoned, "out") {
		t.Fatalf("ineligible case did not preserve seed: pub=%v abandoned=%v", ineligibleFix.publication.published, ineligibleFix.publication.abandoned)
	}
}

func TestNestedRedirectIneligibilityBlocksOuterPublication(t *testing.T) {
	cases := []struct {
		name   string
		script string
	}{
		{
			name:   "group",
			script: "{ fail 1 | cat > inner1; echo ok > inner2; } > out",
		},
		{
			name:   "group_plain_redirect",
			script: "{ fail 1 > inner1; echo ok > inner2; } > out",
		},
		{
			name:   "function",
			script: "run_inner() { fail 1 | cat > inner1; echo ok > inner2; }; run_inner > out",
		},
		{
			name:   "loop_first_round_ineligible",
			script: `for i in 1 2; do case "$i" in 1) fail 1 | cat > inner1;; 2) echo ok > inner2;; esac; done > out`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newEvalFixture(t)
			f.publication.published = map[string]string{"out": "seed\n"}
			out, err := f.run(t, t.Context(), tc.script)
			if err != nil || out.Stop != nil {
				t.Fatalf("outcome=%+v err=%v", out, err)
			}
			if f.publication.published["out"] != "seed\n" {
				t.Fatalf("outer redirect published despite ineligible inner redirect: out=%q pub=%v abandoned=%v",
					f.publication.published["out"], f.publication.published, f.publication.abandoned)
			}
			if !slices.Contains(f.publication.abandoned, "out") {
				t.Fatalf("outer redirect not abandoned: abandoned=%v", f.publication.abandoned)
			}
		})
	}

	t.Run("all_eligible_nested_redirects_publish_outer", func(t *testing.T) {
		f := newEvalFixture(t)
		f.publication.published = map[string]string{"out": "seed\n"}
		out, err := f.run(t, t.Context(), "{ echo a > inner1; echo b > inner2; } > out")
		if err != nil || out.Stop != nil || out.Status != 0 {
			t.Fatalf("outcome=%+v err=%v", out, err)
		}
		if val, ok := f.publication.published["out"]; !ok || val != "" || slices.Contains(f.publication.abandoned, "out") {
			t.Fatalf("eligible outer redirect not published: pub=%v abandoned=%v", f.publication.published, f.publication.abandoned)
		}
	})
}

func TestAbandonedRedirectReportsReasonToStderr(t *testing.T) {
	f := newEvalFixture(t)
	var stderr bytes.Buffer
	f.ports.Streams.Error = &stderr
	f.publication.published = map[string]string{"out": "seed\n"}
	out, err := f.run(t, t.Context(), "{ fail 1 || echo none; } > out")
	if err != nil || out.Stop != nil || out.Status != 0 {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	if f.publication.published["out"] != "seed\n" || !slices.Contains(f.publication.abandoned, "out") {
		t.Fatalf("expected out to remain seed and be abandoned: pub=%v abandoned=%v", f.publication.published, f.publication.abandoned)
	}
	want := "out was not written because fail ended with 1\n"
	if got := stderr.String(); got != want {
		t.Fatalf("stderr = %q, want %q", got, want)
	}

	t.Run("substitution_names_inner_command", func(t *testing.T) {
		f := newEvalFixture(t)
		var errBuf bytes.Buffer
		f.ports.Streams.Error = &errBuf
		f.publication.published = map[string]string{"out": "seed\n"}
		out, err := f.run(t, t.Context(), "cat <(fail 1) > out")
		if err != nil || out.Stop != nil {
			t.Fatalf("outcome=%+v err=%v", out, err)
		}
		want := "out was not written because fail ended with 1\n"
		if got := errBuf.String(); got != want {
			t.Fatalf("stderr = %q, want %q", got, want)
		}
	})

	t.Run("stays_on_program_error_stream_when_stderr_redirected", func(t *testing.T) {
		f := newEvalFixture(t)
		var errBuf bytes.Buffer
		f.ports.Streams.Error = &errBuf
		f.publication.published = map[string]string{"out": "seed\n"}
		out, err := f.run(t, t.Context(), "{ fail 1 || echo none; } 2> err.txt > out")
		if err != nil || out.Stop != nil || out.Status != 0 {
			t.Fatalf("outcome=%+v err=%v", out, err)
		}
		want := "err.txt was not written because fail ended with 1\nout was not written because fail ended with 1\n"
		if got := errBuf.String(); got != want {
			t.Fatalf("program stderr = %q, want %q", got, want)
		}
	})

	t.Run("escapes_control_characters_in_target", func(t *testing.T) {
		f := newEvalFixture(t)
		var errBuf bytes.Buffer
		f.ports.Streams.Error = &errBuf
		f.ports.ShellVariables = map[string]string{"target": "bad\nname\x1b"}
		out, err := f.run(t, t.Context(), `{ fail 1 || echo none; } > "$target"`)
		if err != nil || out.Stop != nil || out.Status != 0 {
			t.Fatalf("outcome=%+v err=%v", out, err)
		}
		want := "bad\\nname\\x1b was not written because fail ended with 1\n"
		if got := errBuf.String(); got != want {
			t.Fatalf("stderr = %q, want %q", got, want)
		}
	})
}
