//go:build darwin || linux

package toolhost

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReadtagsProgramEntryConcreteAndProjectTags(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("HOME", cfgDir)

	env := newPipeSemanticsEnv(t)
	testutil.FailErr(t, "write tags", os.WriteFile(filepath.Join(env.Dir, "tags"), []byte(
		"!_TAG_FILE_FORMAT\t2\t/extended/\n"+
			"!_TAG_FILE_SORTED\t1\t/sorted/\n"+
			"SearchSource\tsrc/search.go\t12;\"\tkind:struct\tline:12\n"+
			"SearchHelper\tsrc/search.go\t20;\"\tkind:function\tline:20\n",
	), 0o644))
	testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(env.Dir, "src"), 0o755))
	testutil.FailErr(t, "write go source", os.WriteFile(filepath.Join(env.Dir, "src", "search.go"), []byte(
		"package src\n\ntype SearchSource struct{}\n\nfunc SearchHelper() {}\n",
	), 0o644))

	// 1. Concrete file lookup with formatter expression through real command program entry.
	out, err := env.Call(t, t.Context(), `readtags -F '(list $input ":" $line #t)' - SearchSource`)
	testutil.FailErr(t, "concrete readtags", err)
	res := decodePipeOutcome(t, out)
	if res.Refusal != nil || res.NativeGaps != 0 || res.Status != 0 || res.Stdout != "src/search.go:12\n" {
		t.Fatalf("concrete readtags: %+v refusal=%+v", res, res.Refusal)
	}

	// 2. Stdin pipeline into readtags -t -.
	out, err = env.Call(t, t.Context(), `printf 'Alpha\ta.go\t5;"\tkind:function\tline:5\n' | readtags -t - -ne - Alpha`)
	testutil.FailErr(t, "stdin readtags", err)
	res = decodePipeOutcome(t, out)
	if res.Refusal != nil || res.NativeGaps != 0 || res.Status != 0 || res.Stdout != "Alpha\ta.go\t5;\"\tkind:function\tline:5\n" {
		t.Fatalf("stdin readtags: %+v refusal=%+v", res, res.Refusal)
	}

	// 3. Generated --project-tags through real command program entry.
	out, err = env.Call(t, t.Context(), `readtags --project-tags -p -ne - Search`)
	testutil.FailErr(t, "project-tags readtags", err)
	res = decodePipeOutcome(t, out)
	if res.Refusal != nil || res.NativeGaps != 0 || res.Status != 0 {
		t.Fatalf("project-tags readtags: %+v refusal=%+v", res, res.Refusal)
	}
	wantGen := "SearchHelper\tsrc/search.go\t5;\"\tkind:function\tline:5\nSearchSource\tsrc/search.go\t3;\"\tkind:type\tline:3\n"
	if res.Stdout != wantGen {
		t.Fatalf("project-tags stdout:\ngot:  %q\nwant: %q", res.Stdout, wantGen)
	}

	// 4. Conflicting --project-tags and -t fails with status 1 before opening either input.
	out, err = env.Call(t, t.Context(), `readtags --project-tags -t tags -l`)
	testutil.FailErr(t, "conflict readtags", err)
	res = decodePipeOutcome(t, out)
	if res.Refusal != nil || res.NativeGaps != 0 || res.Status != 1 || !strings.Contains(res.Stderr, "cannot be combined") {
		t.Fatalf("conflict readtags: %+v refusal=%+v", res, res.Refusal)
	}
}

func TestReadtagsShellOutputRedirectionEnforcesDestinationAuthority(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("HOME", cfgDir)

	env := newPipeSemanticsEnv(t)
	testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(env.Dir, "src"), 0o755))
	testutil.FailErr(t, "write go source", os.WriteFile(filepath.Join(env.Dir, "src", "search.go"), []byte(
		"package src\n\ntype SearchSource struct{}\n\nfunc SearchHelper() {}\n",
	), 0o644))

	// 1. Without a progress checklist, shell output redirection on a read-only
	// readtags command must be refused by write destination authority.
	testutil.FailErr(t, "clear progress", env.ClearProgress())
	out, err := env.Call(t, t.Context(), `readtags --project-tags -p -ne - Search > out.txt`)
	testutil.FailErr(t, "redirect without progress", err)
	res := decodePipeOutcome(t, out)
	if res.State != "rejected" || res.Refusal == nil || res.Refusal.Code != "PROGRESS_MISSING" {
		t.Fatalf("redirect without progress: state=%q refusal=%+v, want rejected PROGRESS_MISSING", res.State, res.Refusal)
	}
	if _, statErr := os.Stat(filepath.Join(env.Dir, "out.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("out.txt should not exist after refused redirect, stat err=%v", statErr)
	}

	// 2. With progress checklist present, outside-root redirection must still be refused.
	env2 := newPipeSemanticsEnv(t)
	testutil.FailErr(t, "mkdir src2", os.MkdirAll(filepath.Join(env2.Dir, "src"), 0o755))
	testutil.FailErr(t, "write go source2", os.WriteFile(filepath.Join(env2.Dir, "src", "search.go"), []byte(
		"package src\n\ntype SearchSource struct{}\n\nfunc SearchHelper() {}\n",
	), 0o644))
	outsidePath := filepath.Join(t.TempDir(), "escape.tags")
	quotedOutside := "'" + strings.ReplaceAll(outsidePath, "'", `'"'"'`) + "'"
	out, err = env2.Call(t, t.Context(), `readtags --project-tags -p -ne - Search > `+quotedOutside)
	testutil.FailErr(t, "redirect outside root", err)
	res = decodePipeOutcome(t, out)
	if res.State != "rejected" || res.Refusal == nil || res.Refusal.Code != "SURVEY_PATH_ESCAPE" ||
		res.Refusal.Details["command"] != "redirect >" || res.Refusal.Details["path"] != outsidePath {
		t.Fatalf("redirect outside root: state=%q refusal=%+v, want rejected SURVEY_PATH_ESCAPE for redirect > %q", res.State, res.Refusal, outsidePath)
	}
	if _, statErr := os.Stat(outsidePath); !os.IsNotExist(statErr) {
		t.Fatalf("outsidePath should not exist after refused redirect, stat err=%v", statErr)
	}

	// 3. Admitted in-root redirection succeeds and writes the exact generated tags.
	out, err = env2.Call(t, t.Context(), `readtags --project-tags -p -ne - Search > out.txt`)
	testutil.FailErr(t, "admitted redirect", err)
	res = decodePipeOutcome(t, out)
	if res.Refusal != nil || res.NativeGaps != 0 || res.Status != 0 {
		t.Fatalf("admitted redirect: %+v refusal=%+v", res, res.Refusal)
	}
	data, readErr := os.ReadFile(filepath.Join(env2.Dir, "out.txt"))
	testutil.FailErr(t, "read redirected output", readErr)
	want := "SearchHelper\tsrc/search.go\t5;\"\tkind:function\tline:5\nSearchSource\tsrc/search.go\t3;\"\tkind:type\tline:3\n"
	if string(data) != want {
		t.Fatalf("redirected output:\ngot:  %q\nwant: %q", string(data), want)
	}
}
