package commands

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// programProbe asks the executor one question about a native program. Effect
// reports whether a program that exited 0 did what it was asked, read from the
// outcome or from the directory the probe acts in.
type programProbe struct {
	// source names the agent's write directory as {w}; a probe that names it
	// acts there, so a refusal is about the program, never about the path.
	program, source string
	// seed names the files the probe works on, so a mutating probe never
	// touches what a later probe reads.
	seed   map[string]string
	effect func(dir string, out command.ProgramOutcome) bool
}

const probeNotes = "first note\nsecond note\n"

// programProbes lists the read-only probes first; each mutating probe works on
// its own file.
var programProbes = []programProbe{
	{program: "ls", source: "ls .", effect: stdoutHas("notes.txt")},
	{program: "cat", source: "cat notes.txt", effect: stdoutIs(probeNotes)},
	{program: "grep", source: "grep note notes.txt", effect: stdoutIs(probeNotes)},
	{program: "stat", source: "stat notes.txt", effect: stdoutHas("notes.txt")},
	{program: "code-rewrite", source: "code-rewrite --path rewrite-probe.go --pattern 'package $A' --rewrite 'package rewritten' --dry-run",
		seed: map[string]string{"rewrite-probe.go": "package probe\n"},
		effect: func(dir string, out command.ProgramOutcome) bool {
			return strings.Contains(out.Stdout, "package rewritten") && fileIs(dir, "rewrite-probe.go", "package probe\n")
		}},
	{program: "repo-map", source: "repo-map", effect: stdoutHas("notes.txt")},
	{program: "summarize", source: "summarize --path notes.txt", effect: func(_ string, out command.ProgramOutcome) bool {
		return strings.TrimSpace(out.Stdout) != ""
	}},
	{program: "mkdir", source: "mkdir {w}/made", effect: func(dir string, _ command.ProgramOutcome) bool {
		info, err := os.Stat(filepath.Join(dir, "made"))
		return err == nil && info.IsDir()
	}},
	{program: "rm", source: "rm {w}/rm-probe.txt", seed: map[string]string{"rm-probe.txt": "remove me\n"},
		effect: func(dir string, _ command.ProgramOutcome) bool {
			_, err := os.Stat(filepath.Join(dir, "rm-probe.txt"))
			return errors.Is(err, fs.ErrNotExist)
		}},
	{program: "tee", source: "printf 'x' | tee {w}/tee-probe.txt", effect: func(dir string, _ command.ProgramOutcome) bool {
		return fileIs(dir, "tee-probe.txt", "x")
	}},
	{program: "edit", source: "edit --path {w}/edit-probe.txt --old-string first --new-string changed",
		seed: map[string]string{"edit-probe.txt": "first note\n"},
		effect: func(dir string, _ command.ProgramOutcome) bool {
			return fileIs(dir, "edit-probe.txt", "changed note\n")
		}},
}

func stdoutIs(want string) func(string, command.ProgramOutcome) bool {
	return func(_ string, out command.ProgramOutcome) bool { return out.Stdout == want }
}

func stdoutHas(want string) func(string, command.ProgramOutcome) bool {
	return func(_ string, out command.ProgramOutcome) bool {
		return strings.Contains(out.Stdout, want)
	}
}

func fileIs(dir, name, want string) bool {
	data, err := os.ReadFile(filepath.Join(dir, name))
	return err == nil && string(data) == want
}

// profileRefusals are the typed answers for a program the agent may not run.
var profileRefusals = []string{"COMMAND_EFFECT_NOT_ALLOWED", "COMMAND_OPERATION_NOT_ALLOWED"}

func snapshotDirTree(t *testing.T, root string) map[string]string {
	t.Helper()
	snap := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			snap[rel+"/"] = ""
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		snap[rel] = string(data)
		return nil
	})
	testutil.FailErr(t, "snapshot directory tree", err)
	return snap
}

// probeProgram runs one probe and reports whether the host refused it. A run
// must exit 0 and show its effect, and a refusal must be typed and leave the
// world as it was; anything else fails the test.
func probeProgram(t *testing.T, s *replaySession, probe programProbe, writeDir string) (refused bool) {
	t.Helper()
	dir := s.dir
	if strings.Contains(probe.source, "{w}") {
		dir = filepath.Join(s.dir, writeDir)
		testutil.FailErr(t, "create write directory", os.MkdirAll(dir, 0o755))
	}
	for name, body := range probe.seed {
		testutil.FailErr(t, "seed "+name, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644))
	}
	if probe.program == "edit" {
		s.h.SeedDeliveredEditorReads(t, s.session, filepath.ToSlash(filepath.Join(writeDir, "edit-probe.txt")))
	}
	beforeTree := snapshotDirTree(t, dir)
	source := strings.ReplaceAll(probe.source, "{w}", filepath.ToSlash(writeDir))
	result := s.call(t, "command", map[string]any{"command": source})
	out, hasOutcome := probeOutcome(t, result)
	if hasOutcome && out.State == "running" {
		out = s.h.SettledCommandOutcome(t, s.session, result.Content)
	}
	typed := slices.ContainsFunc(result.Feedback, func(f wire.ToolFeedback) bool { return slices.Contains(profileRefusals, f.Code) }) ||
		(hasOutcome && slices.Contains(profileRefusals, out.StopCode)) ||
		(hasOutcome && out.Refusal != nil && slices.Contains(profileRefusals, out.Refusal.Code))
	switch {
	case typed:
		if hasOutcome && probe.effect(dir, out) {
			t.Fatalf("%s was refused but its effect happened: %+v", source, out)
		}
		afterTree := snapshotDirTree(t, dir)
		if len(afterTree) != len(beforeTree) {
			t.Fatalf("%s was refused but changed directory entries: before=%v after=%v", source, beforeTree, afterTree)
		}
		for k, v := range beforeTree {
			if after, ok := afterTree[k]; !ok || after != v {
				t.Fatalf("%s was refused but changed %q: before=%q after=%q (present=%v)", source, k, v, after, ok)
			}
		}
		return true
	case hasOutcome && out.State == "completed" && out.Status == 0 && out.Refusal == nil && probe.effect(dir, out):
		return false
	default:
		t.Fatalf("%s neither ran with its effect nor was refused by profile: outcome %+v, feedback %+v", source, out, result.Feedback)
		return false
	}
}

// probeOutcome decodes the program outcome a command result carries.
func probeOutcome(t *testing.T, result *wire.ToolResult) (command.ProgramOutcome, bool) {
	t.Helper()
	_, body, _, ok := hostmarker.SplitToolJSONBody(result.Content)
	if !ok {
		return command.ProgramOutcome{}, false
	}
	var out command.ProgramOutcome
	if json.Unmarshal([]byte(body), &out) != nil || out.ProgramID == "" {
		return command.ProgramOutcome{}, false
	}
	return out, true
}

// The probe below is only worth anything if the profiles disagree about something.
func TestProgramReachDistinguishesProfiles(t *testing.T) {
	guards := newProgramHost(t).h.Sessions.Manager.Coordinator.Guards
	implement, readonly := guards.ProgramReach(t.Context(), "implement", ""), guards.ProgramReach(t.Context(), "explore_readonly", "")
	if !implement("rm") || readonly("rm") || !readonly("cat") {
		t.Fatalf("rm implement=%v readonly=%v, cat readonly=%v", implement("rm"), readonly("rm"), readonly("cat"))
	}
	surface := guards.ProgramReach(t.Context(), "coordinator", "observe_plan")
	if surface("rm") || !surface("cat") {
		t.Fatalf("read-only surface: rm=%v cat=%v", surface("rm"), surface("cat"))
	}
}

// What reach says about a native program is what the executor then does with it.
func TestProgramReachMatchesTheExecutor(t *testing.T) {
	// writeDir is inside each profile's write scope.
	agents := []struct{ id, profile, writeDir string }{
		{"implementer", "implement", "."},
		{"path-explorer", "explore_readonly", "."},
		{"plan-writer", "plan_write_only", filepath.Join(settingsoverlay.DirName(), "blueprints")},
		{"plan-reviewer", "plan_review_readonly", "."},
	}
	p := newProgramHost(t)
	asserted := 0
	for _, agent := range agents {
		t.Run(agent.id, func(t *testing.T) {
			s := p.replay(t)
			p.h.SetAgentType(t, s.session, agent.id)
			reach := p.h.Sessions.Manager.Coordinator.Guards.ProgramReach(t.Context(), agent.profile, "")
			if reach == nil {
				t.Fatal("no reach answer")
			}
			for _, probe := range programProbes {
				t.Run(probe.program, func(t *testing.T) {
					if refused := probeProgram(t, s, probe, agent.writeDir); reach(probe.program) == refused {
						t.Fatalf("reach says %v, executor refused = %v", reach(probe.program), refused)
					}
					asserted++
				})
			}
		})
	}
	if want := len(agents) * len(programProbes); asserted != want {
		t.Fatalf("asserted %d of %d agent and program cells", asserted, want)
	}
	t.Logf("asserted %d agent and program cells on one host", asserted)
}

// offeredProgram is one program offer as a reader receives it, filled from a
// declared example of the facts it names.
type offeredProgram struct {
	source   string
	examples map[string]any
}

// readerWords fills the words an offer leaves for its reader.
var readerWords = strings.NewReplacer("FILE", "notes.txt", "PATH", "notes.txt", "SYMBOL", "note", "A,Bp", "1,2p")

// offeredPrograms resolves every program offer of a rule, alternatives
// included, over each example the rule declares. It returns the distinct
// programs and the offers no example fills, which no reader could be shown.
func offeredPrograms(t *testing.T, rule *oar.Rule) (programs []offeredProgram, unfilled []string) {
	t.Helper()
	entry := guidance.HintEntry{Tools: rule.Tools()}
	reach := toolreach.Offered([]string{toolreach.ProgramTool}).WithProgramTable(
		toolreach.TableFromPrograms(func(string) bool { return true }).WithDatabaseCommands(func(context.Context, []string) bool { return true }),
	)
	seen := map[string]bool{}
	var walk func(steps []oar.NextStep)
	walk = func(steps []oar.NextStep) {
		for _, step := range steps {
			walk(step.Or)
			if len(step.Program) == 0 {
				continue
			}
			alone := step
			alone.Or = nil
			offer := &oar.Rule{ID: rule.ID, NextSteps: &oar.NextSteps{Steps: []oar.NextStep{alone}}}
			filled := false
			for _, scenario := range rule.Scenarios {
				gc := oar.NewGuardContext()
				gc.Reach = reach
				gc.ObservationData = guidance.ScenarioVars(entry, scenario)
				if running, _ := gc.ObservationData["process_running"].(bool); running {
					gc.Execution.ProcessRunning = true
				}
				resolved := oar.ResolveNextSteps(t.Context(), offer, gc)
				testutil.FailErr(t, rule.ID+" example "+scenario.ID, resolved.Err)
				for _, call := range resolved.Calls {
					filled = true
					source, _ := call.Args[toolreach.ProgramTool].(string)
					if source = readerWords.Replace(source); !seen[source] {
						seen[source] = true
						programs = append(programs, offeredProgram{source: source, examples: scenario.Vars})
					}
				}
			}
			if !filled {
				unfilled = append(unfilled, strings.Join(step.Program, " "))
			}
		}
	}
	walk(rule.NextSteps.Steps)
	return programs, unfilled
}

// nameExampleFolder gives the session's folder the name its example uses, for
// the folder's variable and for its database. records.db is the host's own.
func nameExampleFolder(t *testing.T, s *replaySession, examples map[string]any) {
	t.Helper()
	database, _ := examples["database_discovery"].(string)
	name := strings.TrimSuffix(path.Base(strings.Trim(database, `"`)), ".db")
	if folder, _, cited := citedExample(examples); cited {
		name = folder
	} else if database == "" || name+".db" == recordrelations.RecordsName {
		return
	}
	_, err := s.h.DB.ExecContext(t.Context(), "UPDATE project_roots SET label = ?, variable = ? WHERE project_id = ?", name, project.AllocateRootVariable(name, nil, nil), s.project)
	testutil.FailErr(t, "name example folder", err)
}

// citedExample splits the file an example cites into its folder's variable and
// its path there.
func citedExample(examples map[string]any) (folder, file string, ok bool) {
	cited, _ := examples["citation_file"].(string)
	return projectroot.ParseVariablePrefix(strings.Trim(cited, `"`))
}

// seedExamples makes what the examples name exist: a file when the path has an
// extension, otherwise a directory with one inside, and a relation.
func seedExamples(t *testing.T, s *replaySession, examples map[string]any) {
	t.Helper()
	named, _ := examples["path"].(string)
	if _, file, cited := citedExample(examples); cited {
		named = file
	}
	if named != "" && named != "." {
		file := filepath.Join(s.dir, filepath.FromSlash(named))
		if filepath.Ext(named) == "" {
			file = filepath.Join(file, "notes.txt")
		}
		testutil.FailErr(t, "create example directory", os.MkdirAll(filepath.Dir(file), 0o755))
		testutil.FailErr(t, "create example file", os.WriteFile(file, []byte(probeNotes), 0o644))
	}
	database, _ := examples["database_discovery"].(string)
	relation, _ := examples["database_relation"].(string)
	// A record relation is the host's own and exists in every database.
	if _, isRecord := recordrelations.Lookup(relation); database != "" && relation != "" && !isRecord {
		runToSuccess(t, s, "sqlite3 "+database+" 'CREATE TABLE "+relation+"(body TEXT)'")
	}
}

func runToSuccess(t *testing.T, s *replaySession, source string) {
	t.Helper()
	result := s.call(t, "command", map[string]any{"command": source})
	if result.Outcome == wire.ToolResultOutcomeRejected {
		t.Fatalf("%s refused: %s", source, result.Content)
	}
	if out := s.h.SettledCommandOutcome(t, s.session, result.Content); out.State != "completed" || out.Status != 0 {
		t.Fatalf("%s did not succeed: %+v", source, out)
	}
}

// Every native program a next step offers runs as written, filled from the
// examples its rule declares the way an occurrence fills it.
func TestOfferedProgramsParseAndRun(t *testing.T) {
	loader, err := oar.NewLoader(filepath.Join(configlayout.FindModuleRoot(), "..", "schemas"))
	testutil.FailErr(t, "open rule schemas", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load rules", err)
	p := newProgramHost(t)
	ran := map[string]bool{}
	for _, rule := range rules.All() {
		if rule.NextSteps == nil {
			continue
		}
		programs, unfilled := offeredPrograms(t, rule)
		for _, offer := range unfilled {
			t.Errorf("%s offers %q, which none of its examples fills", rule.ID, offer)
		}
		for _, program := range programs {
			// Signaling needs a live job, and nothing here should be signaled.
			if ran[program.source] || strings.HasPrefix(program.source, "kill ") {
				continue
			}
			ran[program.source] = true
			t.Run(program.source, func(t *testing.T) {
				s := p.replay(t)
				nameExampleFolder(t, s, program.examples)
				seedExamples(t, s, program.examples)
				runToSuccess(t, s, program.source)
			})
		}
	}
	if len(ran) == 0 {
		t.Fatal("no programs probed")
	}
	t.Logf("ran %d offered programs on one host", len(ran))
}

// TestNumberedFallbackPreservesBlankLineCoordinates verifies that the numbered
// fallback offered by next-steps rules (cat -n) preserves blank-line coordinates
// rather than skipping blank lines, and distinguishes files with the same basename.
func TestNumberedFallbackPreservesBlankLineCoordinates(t *testing.T) {
	loader, err := oar.NewLoader(filepath.Join(configlayout.FindModuleRoot(), "..", "schemas"))
	testutil.FailErr(t, "open rule schemas", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load rules", err)
	var numberedSource string
	for _, rule := range rules.All() {
		if rule.ID != "READ_IS_DIRECTORY" || rule.NextSteps == nil {
			continue
		}
		programs, _ := offeredPrograms(t, rule)
		for _, prog := range programs {
			if strings.HasPrefix(prog.source, "cat -n ") {
				numberedSource = prog.source
				break
			}
		}
	}
	if numberedSource == "" {
		t.Fatal("READ_IS_DIRECTORY no longer offers cat -n numbered fallback")
	}

	p := newProgramHost(t)
	s := p.replay(t)
	testutil.FailErr(t, "seed root notes.txt with blank line", os.WriteFile(filepath.Join(s.dir, "notes.txt"), []byte("first note\n\nthird note\n"), 0o644))
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(filepath.Join(s.dir, "sub"), 0o755))
	testutil.FailErr(t, "seed same-basename control", os.WriteFile(filepath.Join(s.dir, "sub", "notes.txt"), []byte("sub line 1\nsub line 2\n"), 0o644))

	result := s.call(t, "command", map[string]any{"command": numberedSource})
	out := s.h.SettledCommandOutcome(t, s.session, result.Content)
	if out.State != "completed" || out.Status != 0 {
		t.Fatalf("%s failed: %+v", numberedSource, out)
	}
	lines := strings.Split(strings.TrimSuffix(out.Stdout, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("%s output lines = %q, want 3 lines", numberedSource, lines)
	}
	if !strings.Contains(lines[0], "1") || !strings.Contains(lines[0], "first note") ||
		!strings.Contains(lines[1], "2") ||
		!strings.Contains(lines[2], "3") || !strings.Contains(lines[2], "third note") {
		t.Fatalf("%s did not preserve blank-line coordinates: %q", numberedSource, out.Stdout)
	}
	if strings.Contains(out.Stdout, "sub line") {
		t.Fatalf("%s read same-basename control file: %q", numberedSource, out.Stdout)
	}
}
