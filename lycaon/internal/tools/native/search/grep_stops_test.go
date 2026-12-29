package search

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func stoppingHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, map[string]string{
		"a.txt": "x1y\n",
		"b.txt": "x2y\n" + "x" + strings.Repeat("7", 200000) + "\nx3y\n",
		"c.txt": "x4y\n",
	})
	h.owners.regex.WorkSteps = 20000
	h.tc.Effects.GrepStops = &tools.GrepStops{}
	return h
}

func TestGrepStopContractsAcrossCheckouts(t *testing.T) {
	for _, checkout := range []struct {
		name  string
		setup func(*testing.T, *harness)
	}{
		{name: "active_root", setup: func(*testing.T, *harness) {}},
		{name: "granted_worktree", setup: func(t *testing.T, h *harness) {
			h.cwd = linkedGrepCheckout(t, h)
			installTreeGrants(t, h, h.cwd)
		}},
		{name: "attached_checkout", setup: func(t *testing.T, h *harness) {
			h.cwd = linkedGrepCheckout(t, h)
			h.tc.Source.Roots = append(h.tc.Source.Roots, projectroot.RootRef{ID: "checkout", Label: "checkout", Path: h.cwd})
		}},
	} {
		t.Run(checkout.name, func(t *testing.T) {
			h := stoppingHarness(t)
			checkout.setup(t, h)
			checkGrepMultiFileStop(t, h)
			h.tc.Effects.GrepStops = &tools.GrepStops{}
			checkGrepSingleInputStop(t, h)
		})
	}
}

func linkedGrepCheckout(t *testing.T, h *harness) string {
	t.Helper()
	initGitCheckout(t, h.root, nil)
	checkout := filepath.Join(externalNonTempDir(t), "checkout")
	gitCmd(t, h.root, "worktree", "add", "-q", "--detach", checkout)
	return checkout
}

func checkGrepMultiFileStop(t *testing.T, h *harness) {
	t.Helper()
	r := h.exec("", "grep", "-n", "x[0-9]*y", "a.txt", "b.txt", "c.txt")
	if r.err != nil || r.result.Status != 2 || r.stdout != "a.txt:1:x1y\nb.txt:1:x2y\nc.txt:1:x4y\n" {
		t.Fatalf("multi-file stop: status=%d stdout=%q err=%v", r.result.Status, r.stdout, r.err)
	}
	searches := h.tc.Effects.GrepStops.Searches()
	if len(searches) != 1 {
		t.Fatalf("searches = %+v", searches)
	}
	got := searches[0]
	want := tools.GrepStoppedFile{Path: "b.txt", Line: 2, RecordBytes: 200001, Resource: "regex_work_steps", LinesEmitted: 1}
	if len(got.Stopped) != 1 || got.Stopped[0] != want || got.SearchedFiles != 3 || got.MatchedFiles != 3 || got.PatternLiteral {
		t.Fatalf("search = %+v", got)
	}
}

func TestGrepRecursiveStopReportsEveryInput(t *testing.T) {
	h := stoppingHarness(t)
	r := h.exec("", "grep", "-rc", "x[0-9]*y", ".")
	if r.err != nil || r.result.Status != 2 {
		t.Fatalf("recursive stop: %+v err %v", r.result, r.err)
	}
	searches := h.tc.Effects.GrepStops.Searches()
	if len(searches) != 1 || len(searches[0].Stopped) != 1 ||
		searches[0].Stopped[0].Path != "./b.txt" || searches[0].Stopped[0].Line != 2 {
		t.Fatalf("recursive stop facts = %+v", searches)
	}
	for _, line := range []string{"./a.txt:1\n", "./c.txt:1\n"} {
		if !strings.Contains(r.stdout, line) {
			t.Fatalf("stdout %q lacks %q", r.stdout, line)
		}
	}
	if strings.Contains(r.stdout, "b.txt") {
		t.Fatalf("stopped input printed a partial count: %q", r.stdout)
	}
}

func checkGrepSingleInputStop(t *testing.T, h *harness) {
	t.Helper()
	r := h.exec("", "grep", "x[0-9]*y", "b.txt")
	r.refused(t, "single input", "GREP_MATCH_BUDGET")
	data := toolrejection.AsToolReject(r.err).Data
	if data["grep_input_path"] != "b.txt" || data["grep_stop_line"] != 2 || data["grep_record_bytes"] != int64(200001) ||
		data["grep_stop_resource"] != "regex_work_steps" || data["grep_stop_memory"] != false || data["grep_pattern_literal"] != false {
		t.Fatalf("refusal data = %+v", data)
	}
	if searches := h.tc.Effects.GrepStops.Searches(); len(searches) != 0 {
		t.Fatalf("single input recorded a stop: %+v", searches)
	}
}

func TestGrepStopWithMissingAndMatchingFileReportsOnlyObservedCounts(t *testing.T) {
	h := newHarness(t, map[string]string{
		"stopped.txt": "x2y\n" + "x" + strings.Repeat("7", 200000) + "\nx3y\n",
		"match.txt":   "x4y\n",
	})
	h.owners.regex.WorkSteps = 20000
	h.tc.Effects.GrepStops = &tools.GrepStops{}

	r := h.exec("", "grep", "-n", "x[0-9]*y", "stopped.txt", "missing.txt", "match.txt")
	if r.err != nil || r.result.Status != 2 {
		t.Fatalf("grep with stopped + missing + match: status=%d stdout=%q stderr=%q err=%v", r.result.Status, r.stdout, r.stderr, r.err)
	}
	if !strings.Contains(r.stderr, "missing.txt") {
		t.Fatalf("expected missing.txt error in stderr, got %q", r.stderr)
	}
	searches := h.tc.Effects.GrepStops.Searches()
	if len(searches) != 1 {
		t.Fatalf("searches = %+v, want 1", searches)
	}
	got := searches[0]
	if len(got.Stopped) != 1 || got.Stopped[0].Path != "stopped.txt" || got.SearchedFiles != 2 || got.MatchedFiles != 2 {
		t.Fatalf("observed grep counts = %+v, want stopped=[stopped.txt] searched=2 matched=2", got)
	}

	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load stock hints", err)
	formatter := guidance.NewStaticRejectFormatter(hints)
	first := got.Stopped[0]
	rendered, fmtErr := formatter.Format("GREP_STOPPED_FILES", map[string]any{
		"grep_input_path":                first.Path,
		"grep_stop_line":                 first.Line,
		"grep_record_bytes":              first.RecordBytes,
		"grep_stop_resource":             first.Resource,
		"grep_stop_memory":               first.Memory,
		"grep_lines_emitted_before_stop": first.LinesEmitted,
		"grep_pattern_literal":           got.PatternLiteral,
		"grep_stopped_count":             len(got.Stopped),
		"grep_stopped_inputs":            []string{fmt.Sprintf("%s:%d", first.Path, first.Line)},
		"grep_searched_files":            got.SearchedFiles,
		"grep_matched_files":             got.MatchedFiles,
	})
	testutil.FailErr(t, "format GREP_STOPPED_FILES", fmtErr)
	if strings.Contains(rendered, "Every other file was searched") {
		t.Fatalf("advisory falsely claims every other file was searched when missing.txt could not be read:\n%s", rendered)
	}
	for _, want := range []string{"2 searched", "2 with matches", "1 stopped"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("advisory missing real count %q:\n%s", want, rendered)
		}
	}
}
