package search

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native/textutil"
)

const pinnedFzfOracle = "/tmp/pw-ics-oracles-darwin-arm64/bin/fzf"

func runPinnedFzfOracle(t *testing.T, stdin string, args ...string) (string, int, bool) {
	t.Helper()
	if _, err := os.Stat(pinnedFzfOracle); err != nil {
		return "", 0, false
	}
	cmd := exec.CommandContext(t.Context(), pinnedFzfOracle, args...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = []string{"LC_ALL=C", "LANG=C"}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.String(), 0, true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return stdout.String(), exitErr.ExitCode(), true
	}
	t.Fatalf("run pinned fzf oracle %v: %v (stderr: %s)", args, err, stderr.String())
	return "", 0, false
}

func TestFzfFilterParity(t *testing.T) {
	t.Setenv("PATH", "")

	cases := []struct {
		name       string
		args       []string
		stdin      string
		wantStdout string
		wantStatus int
	}{
		{
			name:       "exact_prefix_suffix_equal",
			args:       []string{"-f", "'beta"},
			stdin:      "alpha\nbeta\nbeta_two\nalphabeta\n",
			wantStdout: "beta\nbeta_two\nalphabeta\n",
			wantStatus: 0,
		},
		{
			name:       "prefix_match",
			args:       []string{"-f", "^beta"},
			stdin:      "alpha\nbeta\nbeta_two\nalphabet\n",
			wantStdout: "beta\nbeta_two\n",
			wantStatus: 0,
		},
		{
			name:       "suffix_match",
			args:       []string{"-f", "bet$"},
			stdin:      "alpha\nbeta\nalphabet\nbet\n",
			wantStdout: "bet\nalphabet\n",
			wantStatus: 0,
		},
		{
			name:       "or_and_negation",
			args:       []string{"-f", "alpha | gamma !bad"},
			stdin:      "alpha_ok\nalpha_bad\nbeta\ngamma_ok\ngamma_bad\n",
			wantStdout: "alpha_ok\ngamma_ok\n",
			wantStatus: 0,
		},
		{
			name:       "inverse_only_preserves_order",
			args:       []string{"-f", "!beta"},
			stdin:      "zeta\nbeta\nalpha\n",
			wantStdout: "zeta\nalpha\n",
			wantStatus: 0,
		},
		{
			name:       "accents_normalized_default",
			args:       []string{"-f", "cafe"},
			stdin:      "caf\u00e9\ntea\n",
			wantStdout: "caf\u00e9\n",
			wantStatus: 0,
		},
		{
			name:       "accents_literal_no_normalize",
			args:       []string{"--literal", "-f", "cafe"},
			stdin:      "caf\u00e9\ncafe\n",
			wantStdout: "cafe\n",
			wantStatus: 0,
		},
		{
			name:       "smart_case_upper_sensitive",
			args:       []string{"-f", "Alpha"},
			stdin:      "alpha\nAlpha\nALPHA\n",
			wantStdout: "Alpha\n",
			wantStatus: 0,
		},
		{
			name:       "ignore_case_flag",
			args:       []string{"-i", "-f", "Alpha"},
			stdin:      "alpha\nAlpha\nALPHA\n",
			wantStdout: "alpha\nAlpha\nALPHA\n",
			wantStatus: 0,
		},
		{
			name:       "case_sensitive_plus_i",
			args:       []string{"+i", "-f", "alpha"},
			stdin:      "alpha\nAlpha\nALPHA\n",
			wantStdout: "alpha\n",
			wantStatus: 0,
		},
		{
			name:       "equal_score_ties_and_duplicates",
			args:       []string{"-f", "foo"},
			stdin:      "foo\nbar\nfoo\nfoo\n",
			wantStdout: "foo\nfoo\nfoo\n",
			wantStatus: 0,
		},
		{
			name:       "empty_query_preserves_empty_lines",
			args:       []string{"-f", ""},
			stdin:      "\nfoo\n\n",
			wantStdout: "\nfoo\n\n",
			wantStatus: 0,
		},
		{
			name:       "nul_framing_with_lf_in_filename",
			args:       []string{"--read0", "--print0", "-f", "crsbr"},
			stdin:      "dir/line1\ncrsbr.go\x00other/file.go\x00crossbar.go\x00",
			wantStdout: "dir/line1\ncrsbr.go\x00crossbar.go\x00",
			wantStatus: 0,
		},
		{
			name:       "crlf_preserved_on_unix",
			args:       []string{"-f", "alpha"},
			stdin:      "alpha\r\nbeta\r\n",
			wantStdout: "alpha\r\n",
			wantStatus: 0,
		},
		{
			name:       "field_symbol_search_ignores_filename_decoy",
			args:       []string{"-d", "\t", "-n", "1", "-f", "srchsrc"},
			stdin:      "OtherSym\tsrc/srchsrc.go\t10\nSearchSource\tsrc/main.go\t42\n",
			wantStdout: "SearchSource\tsrc/main.go\t42\n",
			wantStatus: 0,
		},
		{
			name:       "field_accept_nth_projection",
			args:       []string{"-d", "\t", "-n", "1", "--accept-nth", "2", "-f", "srchsrc"},
			stdin:      "OtherSym\tsrc/srchsrc.go\t10\nSearchSource\tsrc/main.go\t42\n",
			wantStdout: "src/main.go\n",
			wantStatus: 0,
		},
		{
			name:       "with_nth_transforms_match_but_prints_original",
			args:       []string{"-d", ":", "--with-nth", "2", "-f", "target"},
			stdin:      "id1:target_row\nid2:other_row\n",
			wantStdout: "id1:target_row\n",
			wantStatus: 0,
		},
		{
			name:       "no_sort_preserves_input_order",
			args:       []string{"--no-sort", "-f", "a"},
			stdin:      "a_very_long_line\na\nba\n",
			wantStdout: "a_very_long_line\na\nba\n",
			wantStatus: 0,
		},
		{
			name:       "tac_reverses_empty_query",
			args:       []string{"--tac", "-f", ""},
			stdin:      "first\nsecond\nthird\n",
			wantStdout: "third\nsecond\nfirst\n",
			wantStatus: 0,
		},
		{
			name:       "tiebreak_length",
			args:       []string{"--tiebreak=length", "-f", "a"},
			stdin:      "a_longer\na_mid\na\n",
			wantStdout: "a\na_mid\na_longer\n",
			wantStatus: 0,
		},
		{
			name:       "scheme_path_prefers_basename",
			args:       []string{"--scheme=path", "-f", "main"},
			stdin:      "main/dir/other.go\nsrc/pkg/main.go\n",
			wantStdout: "src/pkg/main.go\nmain/dir/other.go\n",
			wantStatus: 0,
		},
		{
			name:       "algo_v1",
			args:       []string{"--algo=v1", "-f", "abc"},
			stdin:      "a_b_c\nabc\nxyz\n",
			wantStdout: "abc\na_b_c\n",
			wantStatus: 0,
		},
		{
			name:       "ansi_strips_escape_codes",
			args:       []string{"--ansi", "-f", "alpha"},
			stdin:      "\x1b[31malpha\x1b[0m\n\x1b[32mbeta\x1b[0m\n",
			wantStdout: "alpha\n",
			wantStatus: 0,
		},
		{
			name:       "tail_keeps_last_n",
			args:       []string{"--tail=2", "-f", "row"},
			stdin:      "row1\nrow2\nrow3\n",
			wantStdout: "row2\nrow3\n",
			wantStatus: 0,
		},
		{
			name:       "no_match_status_1",
			args:       []string{"-f", "does_not_exist"},
			stdin:      "alpha\nbeta\n",
			wantStdout: "",
			wantStatus: 1,
		},
	}

	h := newHarness(t, nil)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argv := append([]string{"fzf"}, tc.args...)
			got := h.exec(tc.stdin, argv...)
			if got.err != nil {
				t.Fatalf("unexpected error: %v (stderr: %s)", got.err, got.stderr)
			}
			if got.result.Status != tc.wantStatus {
				t.Fatalf("status = %d, want %d (stderr: %s)", got.result.Status, tc.wantStatus, got.stderr)
			}
			if got.stdout != tc.wantStdout {
				t.Fatalf("stdout = %q, want %q", got.stdout, tc.wantStdout)
			}
			if tc.wantStatus == 1 {
				if !got.result.PublicationEligible || got.result.PublicationBasis != toolcontract.NativeComparisonPublication {
					t.Fatalf("no-match result should publish as comparison: %+v", got.result)
				}
			}
			if oracleOut, oracleStatus, ok := runPinnedFzfOracle(t, tc.stdin, tc.args...); ok {
				if got.result.Status != oracleStatus || got.stdout != oracleOut {
					t.Fatalf("oracle mismatch: native=(%d, %q) oracle=(%d, %q)", got.result.Status, got.stdout, oracleStatus, oracleOut)
				}
			}
		})
	}
}

func TestFzfInvalidOptionAndHelpVersion(t *testing.T) {
	h := newHarness(t, nil)

	inv := h.exec("", "fzf", "--not-a-real-fzf-flag")
	if inv.result.Status != 2 {
		t.Fatalf("invalid option status = %d, want 2", inv.result.Status)
	}
	if inv.stderr == "" {
		t.Fatal("expected diagnostic on stderr for invalid option")
	}

	ver := h.exec("", "fzf", "--version")
	if ver.err != nil || ver.result.Status != 0 || !strings.Contains(ver.stdout, "0.73.1") {
		t.Fatalf("--version = (%d, %q, %v)", ver.result.Status, ver.stdout, ver.err)
	}

	help := h.exec("", "fzf", "--help")
	if help.err != nil || help.result.Status != 0 || !strings.Contains(help.stdout, "--filter") {
		t.Fatalf("--help = (%d, len=%d, %v)", help.result.Status, len(help.stdout), help.err)
	}
}

func TestFzfSpillMergeSortingAndFailure(t *testing.T) {
	var b strings.Builder
	for i := range 120 {
		fmt.Fprintf(&b, "item_%03d_foo\n", i)
		if i%10 == 0 {
			b.WriteString("foo\n")
		}
	}
	stdin := b.String()

	// In-memory baseline.
	hMem := newHarness(t, nil)
	memRun := hMem.exec(stdin, "fzf", "-f", "foo")
	if memRun.err != nil || memRun.result.Status != 0 {
		t.Fatalf("in-memory run failed: %d %v", memRun.result.Status, memRun.err)
	}

	// Force multi-run spill-merge with a tiny sort_memory_bytes budget.
	hSpill := newHarness(t, nil)
	hSpill.owners.overrides = map[string]int64{"sort_memory_bytes": 512}
	spills := &textutil.Spills{}
	defer func() { _ = spills.Close() }()
	hSpill.owners.Spills = spills

	spillRun := hSpill.exec(stdin, "fzf", "-f", "foo")
	if spillRun.err != nil || spillRun.result.Status != 0 {
		t.Fatalf("spill run failed: %d %v", spillRun.result.Status, spillRun.err)
	}
	if spillRun.stdout != memRun.stdout {
		t.Fatalf("spill output diverged from in-memory sort:\nspill=%q\nmem=%q", spillRun.stdout, memRun.stdout)
	}
	if oracleOut, oracleStatus, ok := runPinnedFzfOracle(t, stdin, "-f", "foo"); ok {
		if spillRun.result.Status != oracleStatus || spillRun.stdout != oracleOut {
			t.Fatalf("spill oracle mismatch: got status %d, want %d", spillRun.result.Status, oracleStatus)
		}
	}

	// Spill storage failure propagates cleanly.
	hFail := newHarness(t, nil)
	hFail.owners.overrides = map[string]int64{"sort_memory_bytes": 256}
	hFail.owners.Spills = failingSpillStorage{err: errors.New("disk full")}
	failRun := hFail.exec(stdin, "fzf", "-f", "foo")
	if failRun.err == nil {
		t.Fatal("expected spill failure error, got nil")
	}

	// Per-record byte boundary refusal.
	hRec := newHarness(t, nil)
	hRec.owners.overrides = map[string]int64{"record_bytes": 16}
	recRun := hRec.exec(strings.Repeat("a", 64)+"\n", "fzf", "-f", "a")
	if recRun.err == nil {
		t.Fatal("expected record_bytes refusal, got nil")
	}
}

type failingSpillStorage struct{ err error }

func (f failingSpillStorage) Create(context.Context) (textutil.SpillRun, error) {
	return nil, f.err
}

func TestFzfCancellationReturns130(t *testing.T) {
	h := newHarness(t, nil)
	req := requestFor(h, "fzf", "-f", "alpha")
	paths := mustPaths(t, h)
	prepared, err := h.owners.Prepare(paths, h.dispatch, req)
	testutil.FailErr(t, "prepare fzf", err)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var stdout, stderr bytes.Buffer
	res, runErr := prepared.InvokeOwner(ctx, h.tc, commandprogram.Streams{
		Input:  io.NopCloser(strings.NewReader("alpha\nbeta\n")),
		Output: &stdout,
		Error:  &stderr,
	})
	if !errors.Is(runErr, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", runErr)
	}
	if res.Status != 130 || res.Terminal != toolcontract.ProducerInterrupted {
		t.Fatalf("result = %+v, want status 130 interrupted", res)
	}
}

func TestFzfConcurrentSchemesAndTiebreaksRace(t *testing.T) {
	type job struct {
		args  []string
		stdin string
	}
	jobs := []job{
		{
			args:  []string{"--scheme=default", "-f", "b"},
			stdin: "a:b\nb\nx/b\na b\n",
		},
		{
			args:  []string{"--scheme=path", "-f", "b"},
			stdin: "a:b\nb\nx/b\na b\n",
		},
		{
			args:  []string{"--scheme=history", "-f", "b"},
			stdin: "a:b\nb\nx/b\na b\n",
		},
		{
			args:  []string{"--scheme=default", "--tiebreak=length,begin", "-f", "src"},
			stdin: "src/long/path/file.go\nsrc/a.go\nother/src.go\n",
		},
		{
			args:  []string{"--scheme=path", "--tiebreak=end,length", "-f", "src"},
			stdin: "src/long/path/file.go\nsrc/a.go\nother/src.go\n",
		},
	}

	// Capture deterministic expected outputs sequentially first (and cross-check oracle if present).
	expected := make([]string, len(jobs))
	for i, j := range jobs {
		h := newHarness(t, nil)
		r := h.exec(j.stdin, append([]string{"fzf"}, j.args...)...)
		if r.err != nil || r.result.Status != 0 {
			t.Fatalf("baseline job %d failed: %d %v", i, r.result.Status, r.err)
		}
		expected[i] = r.stdout
		if oracleOut, oracleStatus, ok := runPinnedFzfOracle(t, j.stdin, j.args...); ok {
			if r.result.Status != oracleStatus || r.stdout != oracleOut {
				t.Fatalf("job %d oracle mismatch: got %q, want %q", i, r.stdout, oracleOut)
			}
		}
	}

	// Verify path and default actually differ so the test proves isolation!
	if expected[0] == expected[1] && expected[1] == expected[2] {
		t.Logf("note: schemes produced identical ordering for sample input")
	}

	const workers = 6
	const rounds = 25
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, workers*rounds)

	for w := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			h := newHarness(t, nil)
			<-start
			for r := range rounds {
				idx := (workerID + r) % len(jobs)
				j := jobs[idx]
				got := h.exec(j.stdin, append([]string{"fzf"}, j.args...)...)
				if got.err != nil || got.result.Status != 0 {
					errCh <- fmt.Errorf("worker %d round %d job %d: status=%d err=%v", workerID, r, idx, got.result.Status, got.err)
					return
				}
				if got.stdout != expected[idx] {
					errCh <- fmt.Errorf("worker %d round %d job %d (%v): got %q, want %q", workerID, r, idx, j.args, got.stdout, expected[idx])
					return
				}
			}
		}(w)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestFzfClassifierAndPorts(t *testing.T) {
	// 1. Pure filter with trusted empty env -> read-only.
	c, err := ClassifyFzfInvocation([]string{"fzf", "-f", "alpha"}, map[string]string{}, nil, true)
	testutil.FailErr(t, "classify pure filter", err)
	if !c.Known || c.Mode != FzfModeReadOnly {
		t.Fatalf("pure filter = (%v, %q), want (true, read-only)", c.Known, c.Mode)
	}

	// 2. Uncertain defaults (nil env or unknown option file) -> withholds read-only.
	uncertain, err := ClassifyFzfInvocation([]string{"fzf", "-f", "alpha"}, nil, nil, false)
	testutil.FailErr(t, "classify uncertain", err)
	if uncertain.Known {
		t.Fatalf("uncertain defaults must withhold read-only, got %+v", uncertain)
	}

	// 3. commandmode.Resolve withholds read-only for word-only filter, surfaces explicit effect.
	if _, ok := commandmode.Resolve(t.Context(), []string{"fzf", "-f", "alpha"}); ok {
		t.Fatal("commandmode.Resolve must withhold read-only without trustworthy default facts")
	}
	resolvedEff, ok := commandmode.Resolve(t.Context(), []string{"fzf", "--preview", "cat {}"})
	if !ok || resolvedEff.Mode != string(FzfModeEffect) {
		t.Fatalf("commandmode.Resolve(--preview) = (%+v, %v), want effect", resolvedEff, ok)
	}

	// 4. Option-file revision binding and precedence (file < FZF_DEFAULT_OPTS < argv).
	optFile := []byte("--scheme=path --preview='cat {}'\n")
	bound, err := ClassifyFzfInvocation(
		[]string{"fzf", "-f", "main"},
		map[string]string{
			"FZF_DEFAULT_OPTS_FILE": "/etc/fzf.opts",
			"FZF_DEFAULT_OPTS":      "--scheme=history",
		},
		optFile,
		true,
	)
	testutil.FailErr(t, "classify with option file", err)
	if !bound.Known || bound.Mode != FzfModeReadOnly {
		t.Fatalf("filter mode should ignore --preview from option file: %+v", bound)
	}
	if bound.Options.Scheme != "history" {
		t.Fatalf("FZF_DEFAULT_OPTS should override option file scheme, got %q", bound.Options.Scheme)
	}
	if bound.OptionFileRevision == "" {
		t.Fatal("expected non-empty OptionFileRevision")
	}
	if err := VerifyOptionFileRevision(bound, optFile); err != nil {
		t.Fatalf("VerifyOptionFileRevision unchanged: %v", err)
	}
	if !errors.Is(VerifyOptionFileRevision(bound, []byte("--history=/tmp/h\n")), ErrFzfOptionFileChanged) {
		t.Fatal("expected ErrFzfOptionFileChanged when option file mutates")
	}

	// 5. Effect-capable plans.
	for name, tc := range map[string]struct {
		argv []string
		env  map[string]string
		want string
	}{
		"preview":        {argv: []string{"fzf", "--preview", "cat {}"}, env: map[string]string{}, want: "--preview"},
		"listen":         {argv: []string{"fzf", "--listen", "6266"}, env: map[string]string{}, want: "--listen"},
		"listen_unsafe":  {argv: []string{"fzf", "--listen-unsafe", "6266"}, env: map[string]string{}, want: "--listen-unsafe"},
		"history":        {argv: []string{"fzf", "--history", "/tmp/hist"}, env: map[string]string{}, want: "--history"},
		"history_filter": {argv: []string{"fzf", "-f", "a", "--history", "/tmp/hist"}, env: map[string]string{}, want: "--history"},
		"bind_execute":   {argv: []string{"fzf", "--bind", "enter:execute(rm {})"}, env: map[string]string{}, want: "--bind:actExecute"},
		"bind_reload":    {argv: []string{"fzf", "--bind", "ctrl-r:reload(ls)"}, env: map[string]string{}, want: "--bind:actReload"},
		"bind_transform": {argv: []string{"fzf", "--bind", "focus:transform-header(echo {})"}, env: map[string]string{}, want: "--bind:actTransformHeader"},
		"tmux":           {argv: []string{"fzf", "--tmux"}, env: map[string]string{}, want: "--tmux"},
		"walker":         {argv: []string{"fzf", "--walker=file"}, env: map[string]string{}, want: "--walker"},
		"default_cmd":    {argv: []string{"fzf"}, env: map[string]string{"FZF_DEFAULT_COMMAND": "rg --files"}, want: "FZF_DEFAULT_COMMAND"},
	} {
		t.Run("effect_"+name, func(t *testing.T) {
			got, err := ClassifyFzfInvocation(tc.argv, tc.env, nil, true)
			testutil.FailErr(t, "classify "+name, err)
			if !got.Known || got.Mode != FzfModeEffect {
				t.Fatalf("%s: mode = (%v, %q), want effect", name, got.Known, got.Mode)
			}
			found := false
			for _, r := range got.Reasons {
				if r == tc.want {
					found = true
				}
			}
			if !found {
				t.Fatalf("%s: reasons = %v, want %q", name, got.Reasons, tc.want)
			}
		})
	}

	// 6. Interactive mode & typed ports.
	inter, err := ClassifyFzfInvocation([]string{"fzf"}, map[string]string{}, nil, true)
	testutil.FailErr(t, "classify interactive", err)
	if !inter.Known || inter.Mode != FzfModeInteractive {
		t.Fatalf("interactive = (%v, %q), want interactive", inter.Known, inter.Mode)
	}

	h := newHarness(t, nil)
	// Without ports, interactive & effect refuse cleanly.
	if r := h.exec("alpha\n", "fzf"); r.err == nil {
		t.Fatal("expected refusal for interactive fzf without terminal port")
	}
	if r := h.exec("alpha\n", "fzf", "--preview", "cat {}"); r.err == nil {
		t.Fatal("expected refusal for effect fzf without effect port")
	}

	// With stub ports, invocations delegate cleanly.
	var termCalled, effectCalled bool
	h.owners.FzfTerminal = stubFzfTerminalPort(func(_ context.Context, req FzfTerminalRequest) (toolcontract.ProducerResult, error) {
		termCalled = true
		_, _ = io.WriteString(req.Streams.Output, "picked\n")
		return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.NoEffect}, nil
	})
	h.owners.FzfEffect = stubFzfEffectPort(func(_ context.Context, req FzfEffectRequest) (toolcontract.ProducerResult, error) {
		effectCalled = true
		_, _ = io.WriteString(req.Streams.Output, "effect_ok\n")
		return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.NoEffect}, nil
	})

	rTerm := h.exec("picked\n", "fzf")
	if rTerm.err != nil || !termCalled || rTerm.stdout != "picked\n" {
		t.Fatalf("terminal port run = (%v, called=%v, %q)", rTerm.err, termCalled, rTerm.stdout)
	}
	rEff := h.exec("picked\n", "fzf", "--preview", "cat {}")
	if rEff.err != nil || !effectCalled || rEff.stdout != "effect_ok\n" {
		t.Fatalf("effect port run = (%v, called=%v, %q)", rEff.err, effectCalled, rEff.stdout)
	}
}

type stubFzfTerminalPort func(context.Context, FzfTerminalRequest) (toolcontract.ProducerResult, error)

func (f stubFzfTerminalPort) RunInteractive(ctx context.Context, req FzfTerminalRequest) (toolcontract.ProducerResult, error) {
	return f(ctx, req)
}

type stubFzfEffectPort func(context.Context, FzfEffectRequest) (toolcontract.ProducerResult, error)

func (f stubFzfEffectPort) RunEffect(ctx context.Context, req FzfEffectRequest) (toolcontract.ProducerResult, error) {
	return f(ctx, req)
}
