package toolhost

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/search"
)

// oracleAnswer is all that a run gives its caller. A long output is known by
// its size and digest.
type oracleAnswer struct {
	Status       int
	StdoutBytes  int
	StdoutSHA256 string
	Stderr       string
	Refusal      string
}

func (a *oracleAnswer) setStdout(out []byte) {
	sum := sha256.Sum256(out)
	a.StdoutBytes, a.StdoutSHA256 = len(out), hex.EncodeToString(sum[:])
}

func recordedOracleAnswer(t *testing.T, run programtest.UpstreamOracleCase) oracleAnswer {
	t.Helper()
	stdout, err := hex.DecodeString(run.StdoutHex)
	testutil.FailErr(t, "decode output of "+run.ID, err)
	return oracleAnswer{
		Status: run.Status, StdoutBytes: max(run.StdoutFullLen, len(stdout)), StdoutSHA256: run.StdoutSHA256, Stderr: run.Stderr,
	}
}

func hostOracleAnswer(outcome command.ProgramOutcome) oracleAnswer {
	answer := oracleAnswer{Status: outcome.Status, Stderr: outcome.Stderr}
	answer.setStdout([]byte(outcome.Stdout))
	if outcome.Refusal != nil {
		answer.Refusal = outcome.Refusal.Code
	}
	return answer
}

// withDifference puts an accepted difference in place of the reference's words.
func (a oracleAnswer) withDifference(t *testing.T, run programtest.UpstreamOracleCase, difference programtest.AcceptedDifference) oracleAnswer {
	t.Helper()
	if difference.Status != nil {
		a.Status = *difference.Status
	}
	if difference.Stdout != nil {
		a.setStdout([]byte(*difference.Stdout))
	}
	if difference.Stderr != nil {
		a.Stderr = *difference.Stderr
	}
	if difference.OwnHelp != "" {
		a.setStdout([]byte(catalogHelp(t, run.Command, difference.OwnHelp)))
	}
	a.Refusal = difference.Refusal
	return a
}

func catalogHelp(t *testing.T, name, topic string) string {
	t.Helper()
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "load command catalog", err)
	index := slices.IndexFunc(catalog.Commands, func(spec toolcontract.CommandSpecification) bool { return spec.Name == name })
	if index < 0 {
		t.Fatalf("%s is not in the catalog", name)
	}
	spec := catalog.Commands[index]
	if topic == programtest.CommandHelp {
		return spec.Help() + "\n"
	}
	text, ok := spec.Expressions.Help(topic)
	if !ok {
		t.Fatalf("%s has no help on %q", name, topic)
	}
	return text
}

// oracleWorkspace is the directory of the recorded runs.
type oracleWorkspace struct {
	*pipeSemanticsEnv
	tags      map[string][]byte
	replayEnv map[string]string
}

func newOracleWorkspace(t *testing.T, replayEnv map[string]string) oracleWorkspace {
	t.Helper()
	tags, err := programtest.LoadReferenceTags()
	testutil.FailErr(t, "load reference tags", err)
	w := oracleWorkspace{pipeSemanticsEnv: newPipeSemanticsEnv(t), tags: tags, replayEnv: replayEnv}
	files := map[string][]byte{
		".oracle_empty.opts": nil,
		"demo.c":             []byte("int SearchSource(void) {return 1;}\n"),
		"other.c":            []byte("int HelperFunc(void) {return 3;}\n"),
	}
	maps.Copy(files, tags)
	for name, content := range files {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(w.Dir, name), content, 0o600))
	}
	return w
}

func (w oracleWorkspace) run(t *testing.T, tc programtest.UpstreamOracleCase) command.ProgramOutcome {
	t.Helper()
	implicit := filepath.Join(w.Dir, "tags")
	if tc.Tags == "" {
		testutil.FailErr(t, "remove default tags", os.RemoveAll(implicit))
	} else {
		testutil.FailErr(t, "write default tags", os.WriteFile(implicit, w.tags[tc.Tags], 0o600))
	}
	stdin, err := hex.DecodeString(tc.StdinHex)
	testutil.FailErr(t, "decode input of "+tc.ID, err)
	return runOracleScript(t, w.pipeSemanticsEnv, buildOracleReplayScript(t, w.Dir, tc, stdin, w.replayEnv))
}

func runOracleScript(t *testing.T, env *pipeSemanticsEnv, script string) command.ProgramOutcome {
	t.Helper()
	out, err := env.Call(t, t.Context(), script)
	if err != nil {
		t.Fatalf("env.Call(%q): %v", script, err)
	}
	return decodePipeOutcome(t, out)
}

func buildOracleReplayScript(t *testing.T, workspace string, tc programtest.UpstreamOracleCase, stdinBytes []byte, replayEnv map[string]string) string {
	t.Helper()
	var b strings.Builder
	keys := make([]string, 0, len(replayEnv))
	for k := range replayEnv {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		v := replayEnv[k]
		if k == "FZF_DEFAULT_OPTS_FILE" && v == "/dev/null" {
			v = ".oracle_empty.opts"
		}
		fmt.Fprintf(&b, "%s=%s ", k, oracleShellQuote(v))
	}
	b.WriteString(tc.Command)
	for _, arg := range tc.Argv {
		b.WriteByte(' ')
		b.WriteString(oracleShellQuote(arg))
	}
	if len(stdinBytes) > 0 {
		stdinPath := filepath.Join(workspace, ".oracle_stdin.bin")
		if err := os.WriteFile(stdinPath, stdinBytes, 0o600); err != nil {
			t.Fatalf("write stdin fixture for %s: %v", tc.ID, err)
		}
		b.WriteString(" < '.oracle_stdin.bin'")
	}
	return b.String()
}

func oracleShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// The reference decides what a run answers. Where we answer differently, the
// list of accepted differences states our answer and the reason, and an entry
// that is no longer true fails like any other wrong answer.
func TestUpstreamOracleDifferentialReplay(t *testing.T) {
	t.Parallel()
	suite, err := programtest.LoadUpstreamOracles()
	testutil.FailErr(t, "load reference runs", err)
	groups, err := programtest.LoadAcceptedDifferences()
	testutil.FailErr(t, "load accepted differences", err)
	accepted := map[string]programtest.AcceptedDifference{}
	for _, group := range groups {
		if group.Reason == "" {
			t.Errorf("accepted differences without a reason: %v", group.Runs)
		}
		for id, difference := range group.Runs {
			if _, twice := accepted[id]; twice {
				t.Errorf("%s: two accepted differences", id)
			}
			accepted[id] = difference
		}
	}

	var runs []programtest.UpstreamOracleCase
	for _, run := range suite.Oracles {
		if run.Interactive() {
			continue
		}
		runs = append(runs, run)
		if difference, ok := accepted[run.ID]; ok {
			if reference := recordedOracleAnswer(t, run); reference.withDifference(t, run, difference) == reference {
				t.Errorf("%s: the accepted difference equals the reference", run.ID)
			}
		}
	}
	for id := range accepted {
		if !slices.ContainsFunc(runs, func(run programtest.UpstreamOracleCase) bool { return run.ID == id }) {
			t.Errorf("%s: accepted difference of a run that is not replayed", id)
		}
	}

	// Runs share a workspace, so each group has its own.
	for group := range slices.Chunk(runs, len(runs)/8+1) {
		t.Run(group[0].ID, func(t *testing.T) {
			t.Parallel()
			workspace := newOracleWorkspace(t, suite.ReplayEnv)
			for _, run := range group {
				reference := recordedOracleAnswer(t, run)
				want := reference
				if difference, ok := accepted[run.ID]; ok {
					want = reference.withDifference(t, run, difference)
				}
				outcome := workspace.run(t, run)
				if got := hostOracleAnswer(outcome); got != want {
					t.Errorf("%s: %s %q\n got %+v\nwant %+v\nas an accepted difference: %s", run.ID, run.Command, run.Argv, got, want, describeOracleDifference(t, run, reference, outcome))
				}
			}
		})
	}
}

// No installed program answers in place of ours.
func TestSearchCommandsNeedNothingOnPath(t *testing.T) {
	t.Setenv("PATH", "")
	env, _ := newIndexedPipelineEnv(t, search.PlanModeAuto, 0, nil)
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(env.Dir, "crossbar.go"), []byte("package p\n\nfunc Crossbar() {}\n"), 0o600))
	for program, want := range map[string]string{
		"rg --files | fzf -f crsbr":                     "crossbar.go\n",
		"find . -name '*.go'":                           "./crossbar.go\n",
		"readtags --project-tags -F '$name' - Crossbar": "Crossbar",
	} {
		if out := runOracleScript(t, env, program); out.Status != 0 || out.Stdout != want {
			t.Errorf("%s: status %d, output %q, error %q", program, out.Status, out.Stdout, out.Stderr)
		}
	}
}

// describeOracleDifference writes an answer as the list would state it.
func describeOracleDifference(t *testing.T, run programtest.UpstreamOracleCase, reference oracleAnswer, outcome command.ProgramOutcome) string {
	t.Helper()
	got := hostOracleAnswer(outcome)
	difference := programtest.AcceptedDifference{Refusal: got.Refusal}
	if got.Status != reference.Status {
		difference.Status = &got.Status
	}
	if got.StdoutSHA256 != reference.StdoutSHA256 {
		difference.Stdout = &outcome.Stdout
	}
	if got.Stderr != reference.Stderr {
		difference.Stderr = &got.Stderr
	}
	var line bytes.Buffer
	encoder := json.NewEncoder(&line)
	encoder.SetEscapeHTML(false)
	testutil.FailErr(t, "describe answer", encoder.Encode(map[string]programtest.AcceptedDifference{run.ID: difference}))
	return line.String()
}

func TestUpstreamOracleOptionFileSemantics(t *testing.T) {
	t.Parallel()
	suite, err := programtest.LoadUpstreamOracles()
	if err != nil {
		t.Fatalf("LoadUpstreamOracles: %v", err)
	}
	var basic programtest.UpstreamOracleCase
	for _, c := range suite.Oracles {
		if c.ID == "fzf-basic-filter" {
			basic = c
			break
		}
	}
	if basic.ID == "" {
		t.Fatal("fzf-basic-filter not found in upstream oracle suite")
	}
	stdinBytes, err := hex.DecodeString(basic.StdinHex)
	if err != nil {
		t.Fatalf("decode stdin: %v", err)
	}
	wantStdout, err := hex.DecodeString(basic.StdoutHex)
	if err != nil {
		t.Fatalf("decode stdout: %v", err)
	}

	env := newPipeSemanticsEnv(t)
	if err := os.WriteFile(filepath.Join(env.Dir, "empty.opts"), nil, 0o600); err != nil {
		t.Fatalf("write empty.opts: %v", err)
	}
	if err := os.WriteFile(filepath.Join(env.Dir, ".oracle_stdin.bin"), stdinBytes, 0o600); err != nil {
		t.Fatalf("write stdin: %v", err)
	}

	// 1. Authorized empty option file succeeds and matches oracle output.
	emptyScript := buildOracleReplayScript(t, env.Dir, basic, stdinBytes, map[string]string{
		"FZF_DEFAULT_OPTS":      "",
		"FZF_DEFAULT_OPTS_FILE": "empty.opts",
		"LC_ALL":                "C",
	})
	emptyRes := runOracleScript(t, env, emptyScript)
	if emptyRes.Refusal != nil || emptyRes.Status != basic.Status || emptyRes.Stdout != string(wantStdout) {
		t.Fatalf("empty option file: got refusal=%v status=%d stdout=%q, want status=%d stdout=%q",
			emptyRes.Refusal, emptyRes.Status, emptyRes.Stdout, basic.Status, string(wantStdout))
	}

	// 2. Absent option file refuses with READ_PATH_NOT_FOUND rather than falling back.
	absentScript := buildOracleReplayScript(t, env.Dir, basic, stdinBytes, map[string]string{
		"FZF_DEFAULT_OPTS":      "",
		"FZF_DEFAULT_OPTS_FILE": "missing.opts",
		"LC_ALL":                "C",
	})
	absentRes := runOracleScript(t, env, absentScript)
	if absentRes.Refusal == nil || absentRes.Refusal.Code != "READ_PATH_NOT_FOUND" || absentRes.Stdout != "" {
		t.Fatalf("absent option file must refuse with READ_PATH_NOT_FOUND: got %+v", absentRes)
	}

	// 3. Outside-workspace option file (/dev/null) is refused at host authority boundary.
	outsideRes := runOracleScript(t, env, "FZF_DEFAULT_OPTS='' FZF_DEFAULT_OPTS_FILE='/dev/null' LC_ALL='C' fzf '-f' 'crsbr' < '.oracle_stdin.bin'")
	if outsideRes.Refusal == nil || outsideRes.Stdout != "" {
		t.Fatalf("outside-workspace option file must be refused, got %+v", outsideRes)
	}
}
