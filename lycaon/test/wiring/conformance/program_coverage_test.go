package conformance_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/commandsurface/commandsurfacetest"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/test/commandconformance"
)

type catalogIndex struct {
	byName      map[string]toolcontract.CommandSpecification
	aliasTarget map[string]string
	gitSubs     map[string]bool
	gitSubSubs  map[string]bool
}

var localEvaluatorCommands = map[string]bool{
	"set":      true,
	"unset":    true,
	"export":   true,
	"true":     true,
	"false":    true,
	":":        true,
	"test":     true,
	"[":        true,
	"exit":     true,
	"return":   true,
	"break":    true,
	"continue": true,
}

func newCatalogIndex(commands []toolcontract.CommandSpecification) catalogIndex {
	idx := catalogIndex{
		byName:      make(map[string]toolcontract.CommandSpecification, len(commands)),
		aliasTarget: map[string]string{},
		gitSubs:     map[string]bool{},
		gitSubSubs:  map[string]bool{},
	}
	for _, spec := range commands {
		idx.byName[spec.Name] = spec
		for _, alias := range spec.Aliases {
			idx.aliasTarget[alias] = spec.Name
		}
		if strings.HasPrefix(spec.Name, "git ") {
			parts := strings.Fields(spec.Name)
			if len(parts) == 2 {
				idx.gitSubs[parts[1]] = true
			} else if len(parts) == 3 {
				idx.gitSubSubs[parts[1]+" "+parts[2]] = true
			}
		}
	}
	return idx
}

// collectObservedProgramCoverage records only commands and option forms that
// the harness actually started or reached while executing programID.
func collectObservedProgramCoverage(
	t *testing.T,
	runner *conformanceRunner,
	idx catalogIndex,
	programID, program string,
	coveredCommands, coveredForms map[string]bool,
) {
	t.Helper()
	if programID == "" {
		t.Fatalf("empty program ID for observed coverage")
	}
	rows, err := runner.h.DB.QueryContext(t.Context(), `
		SELECT e.native_command, e.canonical, e.arguments_representation, o.inline_body
		FROM invocation_program_executions e
		LEFT JOIN invocation_program_outputs o
		  ON o.program_id = e.program_id AND o.reference = e.arguments_ref AND o.stream = 'arguments'
		WHERE e.program_id = ?
		  AND e.operation_id NOT LIKE 'program %'
		  AND (e.owner_started = 1 OR e.owner_invoked = 1 OR e.state = 'completed')
		ORDER BY e.ordinal`, programID)
	testutil.FailErr(t, "query executed commands for "+programID, err)
	defer rows.Close()
	for rows.Next() {
		var nativeCommand, canonical, representation string
		var inlineBody []byte
		testutil.FailErr(t, "scan executed command", rows.Scan(&nativeCommand, &canonical, &representation, &inlineBody))
		recordObservedExecution(t, idx, nativeCommand, canonical, recordedArguments(t, representation, inlineBody), coveredCommands, coveredForms)
	}
	testutil.FailErr(t, "iterate executed commands", rows.Err())

	nodeRows, err := runner.h.DB.QueryContext(t.Context(), `
		SELECT node_id FROM invocation_program_nodes
		WHERE program_id = ? AND state = 'reached'`, programID)
	testutil.FailErr(t, "query reached nodes for "+programID, err)
	defer nodeRows.Close()
	reached := map[string]bool{}
	for nodeRows.Next() {
		var nodeID string
		testutil.FailErr(t, "scan reached node", nodeRows.Scan(&nodeID))
		reached[nodeID] = true
	}
	testutil.FailErr(t, "iterate reached nodes", nodeRows.Err())
	if len(reached) == 0 || strings.TrimSpace(program) == "" {
		return
	}
	admitted, err := commandsurfacetest.Admit(t, []byte(program), commandsurface.ParseOptions{})
	if err != nil {
		return
	}
	walkReachedLocalStatements(admitted.View(t).Statements, reached, coveredCommands)
}

type executedArguments struct {
	Argv    []string `json:"argv"`
	Command string   `json:"command"`
	Options []struct {
		Option string `json:"option"`
		Scope  string `json:"scope"`
	} `json:"options"`
}

type unlimitedReviewState struct{}

func (unlimitedReviewState) ReserveProgramState(context.Context, int64) (func(), error) {
	return func() {}, nil
}

// recordedArguments decodes the canonical argument record of one execution. A
// record kept outside the row decodes to nothing.
func recordedArguments(t *testing.T, representation string, body []byte) (out executedArguments) {
	t.Helper()
	if len(body) == 0 {
		return out
	}
	digest := sha256.Sum256(body)
	reviewed, release, err := toolcontract.RestoreReviewedOperationInputs(t.Context(), unlimitedReviewState{}, representation, hex.EncodeToString(digest[:]), string(body))
	testutil.FailErr(t, "restore recorded arguments", err)
	defer release()
	arguments, releaseArguments, err := reviewed.Arguments(t.Context(), unlimitedReviewState{})
	testutil.FailErr(t, "read recorded arguments", err)
	defer releaseArguments()
	raw, err := json.Marshal(arguments)
	testutil.FailErr(t, "encode recorded arguments", err)
	testutil.FailErr(t, "decode recorded arguments", json.Unmarshal(raw, &out))
	return out
}

func recordObservedExecution(
	t *testing.T,
	idx catalogIndex,
	nativeCommand, canonical string,
	args executedArguments,
	coveredCommands, coveredForms map[string]bool,
) {
	t.Helper()
	if nativeCommand != "" {
		if _, ok := idx.byName[nativeCommand]; ok {
			coveredCommands[nativeCommand] = true
		}
		if strings.HasPrefix(nativeCommand, "git ") {
			coveredCommands["git"] = true
		}
	}
	if len(args.Argv) > 0 {
		recordInvocation(args.Argv, idx, coveredCommands, coveredForms)
	}
	if args.Command != "" {
		if _, ok := idx.byName[args.Command]; ok {
			coveredCommands[args.Command] = true
		}
		if strings.HasPrefix(args.Command, "git ") {
			coveredCommands["git"] = true
		}
		for _, opt := range args.Options {
			if opt.Option == "" {
				continue
			}
			coveredForms[args.Command+":"+opt.Option] = true
			if opt.Scope == "global" && strings.HasPrefix(args.Command, "git ") {
				coveredForms["git:"+opt.Option] = true
			}
		}
	}
	expected := args.Command
	if expected == "" {
		expected = nativeCommand
	}
	if expected != "" && strings.TrimSpace(canonical) != "" {
		recordCanonicalStatement(t, idx, expected, canonical, coveredCommands, coveredForms)
	}
}

func recordCanonicalStatement(
	t *testing.T,
	idx catalogIndex,
	expectedCommand, canonical string,
	coveredCommands, coveredForms map[string]bool,
) {
	t.Helper()
	admitted, err := commandsurfacetest.Admit(t, []byte(canonical), commandsurface.ParseOptions{})
	if err != nil {
		return
	}
	stmts := admitted.View(t).Statements
	if len(stmts) != 1 {
		return
	}
	sc, ok := stmts[0].Command.(commandsurface.SimpleCommand)
	if !ok || len(sc.Words) == 0 {
		return
	}
	argv := make([]string, 0, len(sc.Words))
	for _, w := range sc.Words {
		if txt, ok := commandsurface.StaticWordText(w); ok {
			argv = append(argv, txt)
		} else {
			argv = append(argv, "placeholder")
		}
	}
	matches := argv[0] == expectedCommand ||
		idx.aliasTarget[argv[0]] == expectedCommand ||
		(argv[0] == "git" && strings.HasPrefix(expectedCommand, "git "))
	if !matches {
		return
	}
	recordInvocation(argv, idx, coveredCommands, coveredForms)
}

func walkReachedLocalStatements(
	stmts []commandsurface.Statement,
	reached map[string]bool,
	coveredCommands map[string]bool,
) {
	for _, stmt := range stmts {
		walkReachedLocalStatement(stmt, reached, coveredCommands)
	}
}

func walkReachedLocalStatement(
	stmt commandsurface.Statement,
	reached map[string]bool,
	coveredCommands map[string]bool,
) {
	stmtReached := reached[string(stmt.ID)]
	switch cmd := stmt.Command.(type) {
	case commandsurface.SimpleCommand:
		if stmtReached && len(cmd.Words) > 0 {
			if name, ok := commandsurface.StaticWordText(cmd.Words[0]); ok && localEvaluatorCommands[name] {
				coveredCommands[name] = true
			}
		}
		for _, w := range cmd.Words {
			walkReachedLocalWordSubstitutions(w, reached, coveredCommands)
		}
		for _, a := range cmd.Assignments {
			walkReachedLocalWordSubstitutions(a.Value, reached, coveredCommands)
		}
	case commandsurface.StatementGroup:
		walkReachedLocalStatements(cmd.Statements, reached, coveredCommands)
	case commandsurface.BinaryCommand:
		walkReachedLocalStatement(cmd.Left, reached, coveredCommands)
		walkReachedLocalStatement(cmd.Right, reached, coveredCommands)
	case commandsurface.Conditional:
		walkReachedLocalStatements(cmd.Condition, reached, coveredCommands)
		walkReachedLocalStatements(cmd.Then, reached, coveredCommands)
		if cmd.Else != nil {
			walkReachedLocalStatement(commandsurface.Statement{Command: *cmd.Else}, reached, coveredCommands)
		}
	case commandsurface.WhileLoop:
		walkReachedLocalStatements(cmd.Condition, reached, coveredCommands)
		walkReachedLocalStatements(cmd.Body, reached, coveredCommands)
	case commandsurface.CaseStatement:
		for _, item := range cmd.Items {
			walkReachedLocalStatements(item.Body, reached, coveredCommands)
		}
	case commandsurface.ForLoop:
		walkReachedLocalStatements(cmd.Body, reached, coveredCommands)
	case commandsurface.TimedCommand:
		walkReachedLocalStatements(cmd.Pipeline, reached, coveredCommands)
	case commandsurface.TrapCommand:
		walkReachedLocalStatements(cmd.Statements, reached, coveredCommands)
	case commandsurface.FunctionDeclaration:
		walkReachedLocalStatement(cmd.Body, reached, coveredCommands)
	case commandsurface.TestExpression:
		if stmtReached {
			coveredCommands["[["] = true
		}
	case commandsurface.EnvironmentDeclaration:
		if stmtReached {
			coveredCommands["export"] = true
		}
		for _, a := range cmd.Assignments {
			walkReachedLocalWordSubstitutions(a.Value, reached, coveredCommands)
		}
		for _, w := range cmd.Words {
			walkReachedLocalWordSubstitutions(w, reached, coveredCommands)
		}
	}
}

func walkReachedLocalWordSubstitutions(
	word commandsurface.DeferredWord,
	reached map[string]bool,
	coveredCommands map[string]bool,
) {
	for _, part := range word.Parts {
		switch p := part.(type) {
		case commandsurface.SubstitutionPart:
			walkReachedLocalStatements(p.Statements, reached, coveredCommands)
		case commandsurface.DoubleQuotedPart:
			for _, inner := range p.Parts {
				if sub, ok := inner.(commandsurface.SubstitutionPart); ok {
					walkReachedLocalStatements(sub.Statements, reached, coveredCommands)
				}
			}
		}
	}
}

func recordInvocation(
	argv []string,
	idx catalogIndex,
	coveredCommands, coveredForms map[string]bool,
) {
	if len(argv) == 0 {
		return
	}
	if argv[0] == "git" {
		recordGitInvocation(argv, idx, coveredCommands, coveredForms)
		return
	}
	bindAndRecord(argv, idx, coveredCommands, coveredForms)
}

func recordGitInvocation(
	argv []string,
	idx catalogIndex,
	coveredCommands, coveredForms map[string]bool,
) {
	coveredCommands["git"] = true
	i := 1
	for i < len(argv) && strings.HasPrefix(argv[i], "-") {
		tok := argv[i]
		if tok == "-C" || tok == "-c" {
			coveredForms["git:"+tok] = true
			i += 2
			continue
		}
		if tok == "--no-pager" {
			coveredForms["git:"+tok] = true
			i++
			continue
		}
		break
	}
	if i >= len(argv) {
		return
	}
	sub := argv[i]
	cmdName := "git " + sub
	if i+1 < len(argv) && idx.gitSubSubs[sub+" "+argv[i+1]] {
		cmdName = "git " + sub + " " + argv[i+1]
	}
	spec, ok := idx.byName[cmdName]
	if !ok {
		return
	}
	coveredCommands[cmdName] = true
	bindSpecForms(spec, argv, coveredForms)
}

func bindAndRecord(
	argv []string,
	idx catalogIndex,
	coveredCommands, coveredForms map[string]bool,
) {
	name := argv[0]
	canonical := name
	if target, ok := idx.aliasTarget[name]; ok {
		coveredCommands[name] = true
		canonical = target
	}
	spec, ok := idx.byName[canonical]
	if !ok {
		return
	}
	coveredCommands[canonical] = true
	bindSpecForms(spec, argv, coveredForms)
}

func bindSpecForms(
	spec toolcontract.CommandSpecification,
	argv []string,
	coveredForms map[string]bool,
) {
	fields := make(commandprogram.Fields, len(argv))
	for i, v := range argv {
		fields[i] = commandprogram.Field{Value: v}
	}
	bound, err := (commandprogram.CatalogBinder{}).Bind(spec, fields)
	if err == nil {
		for _, form := range spec.Forms {
			if len(form.Spellings) == 0 {
				continue
			}
			for _, sp := range form.Spellings {
				if _, ok := bound.Last(sp); ok || len(bound.Global(sp)) > 0 {
					coveredForms[spec.Name+":"+form.Spellings[0]] = true
					break
				}
			}
		}
		return
	}
	// Fallback when an invocation has a non-catalog shorthand (e.g. head -3): match exact option spellings present in argv.
	spellingToKey := map[string]string{}
	shortToKey := map[byte]string{}
	for _, form := range spec.Forms {
		if len(form.Spellings) == 0 {
			continue
		}
		key := spec.Name + ":" + form.Spellings[0]
		for _, sp := range form.Spellings {
			spellingToKey[sp] = key
			if len(sp) == 2 && sp[0] == '-' && sp[1] != '-' {
				shortToKey[sp[1]] = key
			}
		}
	}
	for _, tok := range argv[1:] {
		if tok == "--" {
			break
		}
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			continue
		}
		base, _, _ := strings.Cut(tok, "=")
		if key, ok := spellingToKey[base]; ok {
			coveredForms[key] = true
			continue
		}
		if !strings.HasPrefix(tok, "--") && len(tok) > 2 {
			for j := 1; j < len(tok); j++ {
				if key, ok := shortToKey[tok[j]]; ok {
					coveredForms[key] = true
				}
			}
		}
	}
}

func assertCatalogCoverageGaps(
	t *testing.T,
	catalog toolcontract.LanguageCatalog,
	coveredCommands, coveredForms map[string]bool,
	knownCommands, knownForms map[string]bool,
	golden map[string]string,
) {
	t.Helper()
	missingCommands, staleGapCommands, missingForms, staleGapForms, unknownGolden := diffCoverageGaps(
		catalog, coveredCommands, coveredForms, knownCommands, knownForms, golden,
	)
	if len(unknownGolden) > 0 {
		t.Fatalf("goldenForms contains unknown catalog forms=%v", unknownGolden)
	}
	if len(missingCommands) > 0 || len(missingForms) > 0 {
		t.Fatalf("conformance corpus missing commands=%v; forms=%v", missingCommands, missingForms)
	}
	if len(staleGapCommands) > 0 || len(staleGapForms) > 0 {
		t.Fatalf("conformance known-gap allowlist contains stale or unknown commands=%v; forms=%v", staleGapCommands, staleGapForms)
	}
}

func diffCoverageGaps(
	catalog toolcontract.LanguageCatalog,
	coveredCommands, coveredForms map[string]bool,
	knownCommands, knownForms map[string]bool,
	golden map[string]string,
) (missingCommands, staleGapCommands, missingForms, staleGapForms, unknownGolden []string) {
	catalogCommands := map[string]bool{}
	catalogForms := map[string]bool{}
	for _, spec := range catalog.Commands {
		catalogCommands[spec.Name] = true
		for _, alias := range spec.Aliases {
			catalogCommands[alias] = true
		}
		for _, form := range spec.Forms {
			if len(form.Spellings) == 0 {
				continue
			}
			catalogForms[spec.Name+":"+form.Spellings[0]] = true
		}
	}
	for form := range golden {
		if !catalogForms[form] {
			unknownGolden = append(unknownGolden, form)
		}
	}
	actualUncoveredCommands := map[string]bool{}
	for cmd := range catalogCommands {
		if !coveredCommands[cmd] {
			actualUncoveredCommands[cmd] = true
			if !knownCommands[cmd] {
				missingCommands = append(missingCommands, cmd)
			}
		}
	}
	for cmd := range knownCommands {
		if !actualUncoveredCommands[cmd] {
			staleGapCommands = append(staleGapCommands, cmd)
		}
	}
	actualUncoveredForms := map[string]bool{}
	for form := range catalogForms {
		if !coveredForms[form] {
			actualUncoveredForms[form] = true
			if !knownForms[form] {
				missingForms = append(missingForms, form)
			}
		}
	}
	for form := range knownForms {
		if !actualUncoveredForms[form] {
			staleGapForms = append(staleGapForms, form)
		}
	}
	slices.Sort(missingCommands)
	slices.Sort(staleGapCommands)
	slices.Sort(missingForms)
	slices.Sort(staleGapForms)
	slices.Sort(unknownGolden)
	return missingCommands, staleGapCommands, missingForms, staleGapForms, unknownGolden
}

func TestProgramCoverageCountsOnlyExecutedInvocations(t *testing.T) {
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "load command language v1 catalog", err)
	idx := newCatalogIndex(catalog.Commands)

	runner := newConformanceRunner(t, gate.PostureLight, true)
	c := commandconformance.Case{
		ID:      "coverage-dead-branch-and-unused-fn",
		Program: `unused() { id -n; }; if false; then uname -a; unset UNUSED_VAR; fi; printf 'ok\n'`,
	}
	obs := runner.runCase(t, c)
	if obs.TopLevelReject != "" || obs.Outcome.Refusal != nil || obs.Outcome.State != "completed" {
		t.Fatalf("case did not complete: reject=%q refusal=%+v state=%s", obs.TopLevelReject, obs.Outcome.Refusal, obs.Outcome.State)
	}

	coveredCommands := map[string]bool{}
	coveredForms := map[string]bool{}
	collectObservedProgramCoverage(t, runner, idx, obs.Outcome.ProgramID, c.Program, coveredCommands, coveredForms)

	if !coveredCommands["printf"] || !coveredCommands["false"] {
		t.Fatalf("expected executed commands printf and false to be covered, got %v", coveredCommands)
	}
	for _, dead := range []string{"id", "uname", "unset"} {
		if coveredCommands[dead] {
			t.Errorf("unexecuted command %q must not be counted as covered", dead)
		}
	}
	for _, deadForm := range []string{"id:-n", "uname:-a"} {
		if coveredForms[deadForm] {
			t.Errorf("unexecuted form %q must not be counted as covered", deadForm)
		}
	}

	gitCmds := map[string]bool{}
	gitForms := map[string]bool{}
	recordGitInvocation([]string{"git", "commit", "-m", "-a"}, idx, gitCmds, gitForms)
	if !gitCmds["git commit"] || !gitForms["git commit:-m"] {
		t.Fatalf("expected git commit -m to be recorded, got cmds=%v forms=%v", gitCmds, gitForms)
	}
	if gitForms["git commit:-a"] {
		t.Fatalf("message operand -a after git commit -m must not be counted as option -a")
	}
}

func TestCoverageGapComparisonRejectsUnknownAndStaleEntries(t *testing.T) {
	catalog := toolcontract.LanguageCatalog{
		Commands: []toolcontract.CommandSpecification{
			{
				Name: "alpha",
				Forms: []toolcontract.OptionForm{
					{Spellings: []string{"-a"}},
					{Spellings: []string{"-b"}},
				},
			},
			{Name: "beta"},
		},
	}
	coveredCommands := map[string]bool{"alpha": true}
	coveredForms := map[string]bool{"alpha:-a": true}
	knownCommands := map[string]bool{"alpha": true, "removed-cmd": true}
	knownForms := map[string]bool{"alpha:-a": true, "removed-cmd:-x": true}
	golden := map[string]string{"removed-cmd:-g": "gone_test.go"}

	missingCmds, staleCmds, missingForms, staleForms, unknownGolden := diffCoverageGaps(
		catalog, coveredCommands, coveredForms, knownCommands, knownForms, golden,
	)
	if !slices.Equal(missingCmds, []string{"beta"}) {
		t.Errorf("missingCommands = %v, want [beta]", missingCmds)
	}
	if !slices.Equal(staleCmds, []string{"alpha", "removed-cmd"}) {
		t.Errorf("staleGapCommands = %v, want [alpha removed-cmd]", staleCmds)
	}
	if !slices.Equal(missingForms, []string{"alpha:-b"}) {
		t.Errorf("missingForms = %v, want [alpha:-b]", missingForms)
	}
	if !slices.Equal(staleForms, []string{"alpha:-a", "removed-cmd:-x"}) {
		t.Errorf("staleGapForms = %v, want [alpha:-a removed-cmd:-x]", staleForms)
	}
	if !slices.Equal(unknownGolden, []string{"removed-cmd:-g"}) {
		t.Errorf("unknownGolden = %v, want [removed-cmd:-g]", unknownGolden)
	}
}

// knownUncoveredCommands and knownUncoveredForms record real catalog gaps
// that no conformance program executes yet; entries must be removed as cases
// are added.
var knownUncoveredCommands = map[string]bool{
	"git blame":         true,
	"git checkout":      true,
	"git cherry-pick":   true,
	"git clean":         true,
	"git clone":         true,
	"git fetch":         true,
	"git ls-files":      true,
	"git ls-remote":     true,
	"git merge":         true,
	"git merge-base":    true,
	"git pull":          true,
	"git push":          true,
	"git rebase":        true,
	"git remote":        true,
	"git reset":         true,
	"git revert":        true,
	"git show":          true,
	"git stash":         true,
	"git switch":        true,
	"git worktree":      true,
	"git worktree list": true,
	"pgrep":             true,
	"pkill":             true,
	"set":               true,
}

var knownUncoveredForms = map[string]bool{
	"awk:-f":                              true,
	"cd:-L":                               true,
	"cd:-P":                               true,
	"code-rewrite:--recursive":            true,
	"column:-c":                           true,
	"column:-o":                           true,
	"column:-s":                           true,
	"column:-x":                           true,
	"comm:--check-order":                  true,
	"comm:--nocheck-order":                true,
	"comm:-3":                             true,
	"comm:-i":                             true,
	"cp:-X":                               true,
	"cp:-a":                               true,
	"cp:-c":                               true,
	"cp:-v":                               true,
	"curl:--compressed":                   true,
	"curl:--data-binary":                  true,
	"curl:--data-urlencode":               true,
	"curl:--json":                         true,
	"curl:--unix-socket":                  true,
	"curl:-A":                             true,
	"curl:-D":                             true,
	"curl:-F":                             true,
	"curl:-G":                             true,
	"curl:-I":                             true,
	"curl:-L":                             true,
	"curl:-b":                             true,
	"curl:-c":                             true,
	"curl:-d":                             true,
	"curl:-i":                             true,
	"curl:-k":                             true,
	"curl:-o":                             true,
	"curl:-u":                             true,
	"curl:-w":                             true,
	"cut:--complement":                    true,
	"cut:--output-delimiter":              true,
	"cut:-n":                              true,
	"cut:-s":                              true,
	"cut:-w":                              true,
	"cut:-z":                              true,
	"find:-E":                             true,
	"find:-H":                             true,
	"find:-L":                             true,
	"find:-P":                             true,
	"find:-a":                             true,
	"find:-amin":                          true,
	"find:-atime":                         true,
	"find:-cmin":                          true,
	"find:-ctime":                         true,
	"find:-d":                             true,
	"find:-depth":                         true,
	"find:-false":                         true,
	"find:-gid":                           true,
	"find:-group":                         true,
	"find:-ipath":                         true,
	"find:-iregex":                        true,
	"find:-mmin":                          true,
	"find:-mtime":                         true,
	"find:-newer":                         true,
	"find:-not":                           true,
	"find:-perm":                          true,
	"find:-regex":                         true,
	"find:-s":                             true,
	"find:-size":                          true,
	"find:-true":                          true,
	"find:-uid":                           true,
	"find:-user":                          true,
	"find:-x":                             true,
	"find:-xdev":                          true,
	"fold:-b":                             true,
	"fold:-s":                             true,
	"git add:-A":                          true,
	"git add:-q":                          true,
	"git add:-u":                          true,
	"git blame:--no-pager":                true,
	"git blame:--porcelain":               true,
	"git blame:-C":                        true,
	"git blame:-L":                        true,
	"git blame:-c":                        true,
	"git blame:-e":                        true,
	"git blame:-s":                        true,
	"git branch:--contains":               true,
	"git branch:--merged":                 true,
	"git branch:--no-color":               true,
	"git branch:--no-pager":               true,
	"git branch:--show-current":           true,
	"git branch:-C":                       true,
	"git branch:-a":                       true,
	"git branch:-c":                       true,
	"git branch:-r":                       true,
	"git branch:-v":                       true,
	"git checkout:--detach":               true,
	"git checkout:--no-pager":             true,
	"git checkout:-C":                     true,
	"git checkout:-b":                     true,
	"git checkout:-c":                     true,
	"git checkout:-q":                     true,
	"git cherry-pick:--abort":             true,
	"git cherry-pick:--continue":          true,
	"git cherry-pick:--no-pager":          true,
	"git cherry-pick:--skip":              true,
	"git cherry-pick:-C":                  true,
	"git cherry-pick:-c":                  true,
	"git cherry-pick:-n":                  true,
	"git clean:--no-pager":                true,
	"git clean:-C":                        true,
	"git clean:-c":                        true,
	"git clean:-d":                        true,
	"git clean:-f":                        true,
	"git clean:-n":                        true,
	"git clean:-q":                        true,
	"git clone:--depth":                   true,
	"git clone:--no-pager":                true,
	"git clone:-C":                        true,
	"git clone:-b":                        true,
	"git clone:-c":                        true,
	"git clone:-q":                        true,
	"git commit:--amend":                  true,
	"git commit:--no-edit":                true,
	"git commit:-a":                       true,
	"git config:--get-regexp":             true,
	"git config:--list":                   true,
	"git config:--no-pager":               true,
	"git config:-C":                       true,
	"git config:-c":                       true,
	"git config:-l":                       true,
	"git diff:--exit-code":                true,
	"git diff:--name-only":                true,
	"git diff:--name-status":              true,
	"git diff:--no-color":                 true,
	"git diff:--no-pager":                 true,
	"git diff:--numstat":                  true,
	"git diff:--quiet":                    true,
	"git diff:--shortstat":                true,
	"git diff:--unified":                  true,
	"git diff:-C":                         true,
	"git diff:-c":                         true,
	"git diff:-w":                         true,
	"git diff:-z":                         true,
	"git fetch:--all":                     true,
	"git fetch:--no-pager":                true,
	"git fetch:-C":                        true,
	"git fetch:-c":                        true,
	"git fetch:-p":                        true,
	"git fetch:-q":                        true,
	"git fetch:-t":                        true,
	"git log:--abbrev-commit":             true,
	"git log:--all":                       true,
	"git log:--author":                    true,
	"git log:--decorate":                  true,
	"git log:--first-parent":              true,
	"git log:--graph":                     true,
	"git log:--grep":                      true,
	"git log:--name-only":                 true,
	"git log:--name-status":               true,
	"git log:--no-color":                  true,
	"git log:--no-merges":                 true,
	"git log:--no-pager":                  true,
	"git log:--reverse":                   true,
	"git log:--since":                     true,
	"git log:--stat":                      true,
	"git log:--until":                     true,
	"git log:-C":                          true,
	"git log:-c":                          true,
	"git log:-p":                          true,
	"git ls-files:--exclude-standard":     true,
	"git ls-files:--no-pager":             true,
	"git ls-files:-C":                     true,
	"git ls-files:-c":                     true,
	"git ls-files:-d":                     true,
	"git ls-files:-m":                     true,
	"git ls-files:-o":                     true,
	"git ls-files:-s":                     true,
	"git ls-files:-z":                     true,
	"git ls-remote:--heads":               true,
	"git ls-remote:--no-pager":            true,
	"git ls-remote:--tags":                true,
	"git ls-remote:-C":                    true,
	"git ls-remote:-c":                    true,
	"git ls-remote:-q":                    true,
	"git merge-base:--is-ancestor":        true,
	"git merge-base:--no-pager":           true,
	"git merge-base:-C":                   true,
	"git merge-base:-c":                   true,
	"git merge:--abort":                   true,
	"git merge:--continue":                true,
	"git merge:--ff":                      true,
	"git merge:--ff-only":                 true,
	"git merge:--no-commit":               true,
	"git merge:--no-edit":                 true,
	"git merge:--no-ff":                   true,
	"git merge:--no-pager":                true,
	"git merge:-C":                        true,
	"git merge:-c":                        true,
	"git merge:-m":                        true,
	"git merge:-q":                        true,
	"git pull:--ff-only":                  true,
	"git pull:--no-pager":                 true,
	"git pull:--no-rebase":                true,
	"git pull:--rebase":                   true,
	"git pull:-C":                         true,
	"git pull:-c":                         true,
	"git pull:-q":                         true,
	"git push:--no-pager":                 true,
	"git push:--tags":                     true,
	"git push:-C":                         true,
	"git push:-c":                         true,
	"git push:-q":                         true,
	"git push:-u":                         true,
	"git rebase:--abort":                  true,
	"git rebase:--continue":               true,
	"git rebase:--no-pager":               true,
	"git rebase:--skip":                   true,
	"git rebase:-C":                       true,
	"git rebase:-c":                       true,
	"git remote:--no-pager":               true,
	"git remote:-C":                       true,
	"git remote:-c":                       true,
	"git remote:-v":                       true,
	"git reset:--hard":                    true,
	"git reset:--keep":                    true,
	"git reset:--merge":                   true,
	"git reset:--mixed":                   true,
	"git reset:--no-pager":                true,
	"git reset:--soft":                    true,
	"git reset:-C":                        true,
	"git reset:-c":                        true,
	"git reset:-q":                        true,
	"git restore:--no-pager":              true,
	"git restore:-C":                      true,
	"git restore:-c":                      true,
	"git restore:-s":                      true,
	"git rev-list:--first-parent":         true,
	"git rev-list:--max-count":            true,
	"git rev-list:--no-merges":            true,
	"git rev-list:--no-pager":             true,
	"git rev-list:--reverse":              true,
	"git rev-list:-C":                     true,
	"git rev-list:-c":                     true,
	"git rev-parse:--git-dir":             true,
	"git rev-parse:--is-inside-work-tree": true,
	"git rev-parse:--short":               true,
	"git rev-parse:--show-prefix":         true,
	"git rev-parse:--show-toplevel":       true,
	"git rev-parse:--symbolic-full-name":  true,
	"git rev-parse:-q":                    true,
	"git revert:--abort":                  true,
	"git revert:--continue":               true,
	"git revert:--no-edit":                true,
	"git revert:--no-pager":               true,
	"git revert:--skip":                   true,
	"git revert:-C":                       true,
	"git revert:-c":                       true,
	"git revert:-n":                       true,
	"git show:--format":                   true,
	"git show:--name-only":                true,
	"git show:--name-status":              true,
	"git show:--no-color":                 true,
	"git show:--no-pager":                 true,
	"git show:--oneline":                  true,
	"git show:--stat":                     true,
	"git show:-C":                         true,
	"git show:-c":                         true,
	"git show:-s":                         true,
	"git stash list:--no-pager":           true,
	"git stash list:-C":                   true,
	"git stash list:-c":                   true,
	"git stash:--index":                   true,
	"git stash:--no-pager":                true,
	"git stash:-C":                        true,
	"git stash:-c":                        true,
	"git stash:-m":                        true,
	"git stash:-q":                        true,
	"git stash:-u":                        true,
	"git status:--ignored":                true,
	"git status:--no-pager":               true,
	"git status:-b":                       true,
	"git status:-u":                       true,
	"git status:-z":                       true,
	"git switch:--detach":                 true,
	"git switch:--no-pager":               true,
	"git switch:-C":                       true,
	"git switch:-c":                       true,
	"git switch:-q":                       true,
	"git tag:--no-pager":                  true,
	"git tag:-C":                          true,
	"git tag:-c":                          true,
	"git worktree list:--no-pager":        true,
	"git worktree list:--porcelain":       true,
	"git worktree list:-C":                true,
	"git worktree list:-c":                true,
	"git worktree:--no-pager":             true,
	"git worktree:-C":                     true,
	"git worktree:-b":                     true,
	"git worktree:-c":                     true,
	"grep:--binary-files":                 true,
	"grep:--include-dir":                  true,
	"grep:--label":                        true,
	"grep:--mmap":                         true,
	"grep:-D":                             true,
	"grep:-G":                             true,
	"grep:-I":                             true,
	"grep:-O":                             true,
	"grep:-R":                             true,
	"grep:-S":                             true,
	"grep:-T":                             true,
	"grep:-U":                             true,
	"grep:-Z":                             true,
	"grep:-a":                             true,
	"grep:-d":                             true,
	"grep:-p":                             true,
	"grep:-u":                             true,
	"grep:-z":                             true,
	"gunzip:-c":                           true,
	"gunzip:-f":                           true,
	"gunzip:-k":                           true,
	"gunzip:-l":                           true,
	"gunzip:-q":                           true,
	"gunzip:-t":                           true,
	"gzip:--best":                         true,
	"gzip:--fast":                         true,
	"gzip:-1":                             true,
	"gzip:-N":                             true,
	"gzip:-c":                             true,
	"gzip:-d":                             true,
	"gzip:-f":                             true,
	"gzip:-k":                             true,
	"gzip:-l":                             true,
	"gzip:-n":                             true,
	"gzip:-q":                             true,
	"gzip:-t":                             true,
	"id:-G":                               true,
	"id:-n":                               true,
	"join:-1":                             true,
	"join:-2":                             true,
	"join:-a":                             true,
	"join:-e":                             true,
	"join:-i":                             true,
	"join:-j":                             true,
	"join:-o":                             true,
	"join:-t":                             true,
	"join:-v":                             true,
	"jq:--args":                           true,
	"jq:--indent":                         true,
	"jq:--jsonargs":                       true,
	"jq:--raw-output0":                    true,
	"jq:--rawfile":                        true,
	"jq:--slurpfile":                      true,
	"jq:--stream":                         true,
	"jq:--tab":                            true,
	"jq:--yaml-input":                     true,
	"jq:--yaml-output":                    true,
	"jq:-M":                               true,
	"jq:-R":                               true,
	"jq:-S":                               true,
	"jq:-a":                               true,
	"jq:-f":                               true,
	"jq:-j":                               true,
	"ls:--color":                          true,
	"ls:--group-directories-first":        true,
	"ls:-G":                               true,
	"ls:-H":                               true,
	"ls:-L":                               true,
	"ls:-P":                               true,
	"ls:-U":                               true,
	"ls:-c":                               true,
	"ls:-f":                               true,
	"ls:-g":                               true,
	"ls:-h":                               true,
	"ls:-i":                               true,
	"ls:-k":                               true,
	"ls:-m":                               true,
	"ls:-n":                               true,
	"ls:-o":                               true,
	"ls:-p":                               true,
	"ls:-s":                               true,
	"ls:-t":                               true,
	"ls:-u":                               true,
	"mkdir:-v":                            true,
	"mv:-v":                               true,
	"nproc:--all":                         true,
	"nproc:--ignore":                      true,
	"paste:-d":                            true,
	"paste:-s":                            true,
	"pgrep:-a":                            true,
	"pgrep:-f":                            true,
	"pgrep:-l":                            true,
	"pgrep:-n":                            true,
	"pgrep:-o":                            true,
	"pgrep:-x":                            true,
	"pkill:-f":                            true,
	"pkill:-n":                            true,
	"pkill:-o":                            true,
	"pkill:-s":                            true,
	"pkill:-x":                            true,
	"ps:-a":                               true,
	"ps:-e":                               true,
	"ps:-f":                               true,
	"ps:-o":                               true,
	"ps:-u":                               true,
	"ps:-x":                               true,
	"pwd:-L":                              true,
	"pwd:-P":                              true,
	"read:-d":                             true,
	"rg:--exclude":                        true,
	"rg:--exclude-dir":                    true,
	"rg:--include":                        true,
	"rg:--json":                           true,
	"rg:--no-filename":                    true,
	"rg:--no-messages":                    true,
	"rg:-A":                               true,
	"rg:-B":                               true,
	"rg:-C":                               true,
	"rg:-E":                               true,
	"rg:-H":                               true,
	"rg:-L":                               true,
	"rg:-P":                               true,
	"rg:-T":                               true,
	"rg:-h":                               true,
	"rg:-m":                               true,
	"rg:-q":                               true,
	"rg:-s":                               true,
	"rg:-t":                               true,
	"rg:-v":                               true,
	"rm:-d":                               true,
	"rm:-v":                               true,
	"sed:-I":                              true,
	"sed:-f":                              true,
	"sed:-s":                              true,
	"sed:-u":                              true,
	"sed:-z":                              true,
	"seq:-f":                              true,
	"seq:-s":                              true,
	"seq:-t":                              true,
	"seq:-w":                              true,
	"sort:-V":                             true,
	"sort:-b":                             true,
	"sort:-c":                             true,
	"sort:-f":                             true,
	"sort:-h":                             true,
	"sort:-o":                             true,
	"sort:-s":                             true,
	"stat:--file-system":                  true,
	"summarize:--cursor":                  true,
	"tac:-s":                              true,
	"tar:-v":                              true,
	"touch:-d":                            true,
	"touch:-f":                            true,
	"touch:-r":                            true,
	"touch:-t":                            true,
	"tr:-c":                               true,
	"tr:-t":                               true,
	"uname:-a":                            true,
	"uname:-n":                            true,
	"uname:-r":                            true,
	"uname:-v":                            true,
	"uniq:-f":                             true,
	"uniq:-i":                             true,
	"uniq:-s":                             true,
	"uniq:-w":                             true,
	"uniq:-z":                             true,
	"xargs:-E":                            true,
	"xargs:-J":                            true,
	"xargs:-L":                            true,
	"xargs:-P":                            true,
	"xargs:-d":                            true,
	"xargs:-e":                            true,
	"xargs:-i":                            true,
	"xargs:-l":                            true,
	"xargs:-o":                            true,
	"xargs:-r":                            true,
	"xargs:-s":                            true,
	"xargs:-t":                            true,
	"xargs:-x":                            true,
	"yq:--arg":                            true,
	"yq:--argjson":                        true,
	"yq:--args":                           true,
	"yq:--expression":                     true,
	"yq:--jsonargs":                       true,
	"yq:--raw-output0":                    true,
	"yq:--rawfile":                        true,
	"yq:--slurpfile":                      true,
	"yq:--stream":                         true,
	"yq:--tab":                            true,
	"yq:-0":                               true,
	"yq:-I":                               true,
	"yq:-M":                               true,
	"yq:-N":                               true,
	"yq:-P":                               true,
	"yq:-R":                               true,
	"yq:-S":                               true,
	"yq:-Y":                               true,
	"yq:-a":                               true,
	"yq:-c":                               true,
	"yq:-e":                               true,
	"yq:-i":                               true,
	"yq:-j":                               true,
	"yq:-n":                               true,
	"yq:-o":                               true,
	"yq:-p":                               true,
	"yq:-s":                               true,
	"yq:-y":                               true,
}
