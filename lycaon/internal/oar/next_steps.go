package oar

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

// NextStepsFact is the host fact that carries an occurrence's reachable steps.
// It is computed only for a rule whose copy binds it, and no condition may read
// it, so it can change what a reader is told but never what a rule decides.
const NextStepsFact = "paintedwolf.next_steps"

// stepCallBinding is the exact text of the step's own call.
const stepCallBinding = "call"

// stepFolderBinding is the command word, in a step's program, for the database
// of the reader's one folder. A reader without one cannot make the call.
const stepFolderBinding = "folder_database"

// stepRecordsBinding is the command word, in a step's program, for the session
// records database.
const stepRecordsBinding = "session_records"

// stepLoadBinding is the exact loader call the reader must make before the
// step's call, or empty when the call's tool is already loaded.
const stepLoadBinding = "load"

// NextSteps is the host catalog entry for one rule. It lives outside the rule
// document, which stays portable Open Agent Rules.
type NextSteps struct {
	// Mentions lists tools the rule's copy names without asking for a call.
	Mentions []string   `yaml:"mentions,omitempty"`
	Steps    []NextStep `yaml:"steps,omitempty"`
}

// NextStep is one action a rule can offer.
type NextStep struct {
	// When limits the step to occurrences where this condition holds.
	When string `yaml:"when,omitempty"`
	// Tool names the call. Empty reissues the refused call.
	Tool string `yaml:"tool,omitempty"`
	// Args maps dotted argument paths to values. Strings are copy templates.
	Args map[string]any `yaml:"args,omitempty"`
	// Program is a native program as words, each a copy template. The host quotes
	// it and checks the program as well as the command tool.
	Program []string `yaml:"program,omitempty"`
	// Record names a relation of the records database whose evidence the step
	// reads, for the rows whose columns equal the Where values. Each value is a
	// copy template, or a placeholder word the reader replaces.
	Record string            `yaml:"record,omitempty"`
	Where  map[string]string `yaml:"where,omitempty"`
	// Columns are the columns a Record step reads, instead of all that identify
	// and hold the evidence. With them it may list every row.
	Columns []string `yaml:"columns,omitempty"`
	// Set makes a Record step write instead: a new row with these columns, or
	// the change of the row that Where names. Strings are copy templates.
	Set map[string]any `yaml:"set,omitempty"`
	// Probe is the invocation the host checks for reach when Program shows the
	// reader placeholder words such as a line range. It names the same program.
	Probe []string `yaml:"probe,omitempty"`
	// Operands are Program word positions whose rendered value is a command
	// word the host already quoted, such as a database operand; it is shown
	// verbatim so its variable expands.
	Operands []int `yaml:"operands,omitempty"`
	// Pick maps dotted argument paths, a Program's word positions or a Record's
	// columns to list facts; the reader needs one entry.
	Pick map[string]string `yaml:"pick,omitempty"`
	// Complete says Args is the whole call rather than a shape to finish.
	Complete bool `yaml:"complete,omitempty"`
	// Say is the sentence shown when the call is reachable. It binds {{ call }}
	// and, inside {% if load %}, the loader call {{ load }}.
	Say string `yaml:"say,omitempty"`
	// Otherwise is the sentence shown when When holds and the call is unreachable.
	Otherwise string `yaml:"otherwise,omitempty"`
	// Or lists steps to try in order when this step's call is unreachable.
	Or []NextStep `yaml:"or,omitempty"`
}

// DecodeNextSteps strictly decodes one catalog entry.
func DecodeNextSteps(body []byte) (*NextSteps, error) {
	var out NextSteps
	decoder := yaml.NewDecoder(strings.NewReader(string(body)))
	decoder.KnownFields(true)
	if err := decoder.Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// bindsNextSteps reports whether a rule's copy displays the fact.
func bindsNextSteps(r *Rule) bool {
	for _, name := range copyRefs(r.Copy) {
		if name == NextStepsFact {
			return true
		}
	}
	return false
}

// validateNextSteps rejects a catalog entry that could not render, and any rule
// that lets the fact reach a decision ([OAR-DOC-20] holds for the same reason).
func (l *Loader) validateNextSteps(r *Rule) error {
	if err := rejectCopyOnlyFacts(r.ID, "when", r.When); err != nil {
		return err
	}
	for _, expr := range r.Flow {
		if err := rejectCopyOnlyFacts(r.ID, "flow", expr); err != nil {
			return err
		}
	}
	if r.NextSteps == nil {
		return nil
	}
	known := ruleFactRefs(r)
	selectors := r.Tools()
	for i, step := range r.NextSteps.Steps {
		if err := l.validateNextStep(step, known, selectors, fmt.Sprintf("rule %s next-steps[%d]", r.ID, i)); err != nil {
			return err
		}
	}
	return nil
}

// copyOnlyFacts are resolved for copy after a rule has decided.
var copyOnlyFacts = []string{NextStepsFact, oarcopy.ReasonCauseFact, oarcopy.ReasonFixFact}

func rejectCopyOnlyFacts(ruleID, field, expr string) error {
	if strings.TrimSpace(expr) == "" {
		return nil
	}
	refs, err := oarcore.ConditionReferences(expr)
	if err != nil {
		return err
	}
	passages, err := oarcopy.LoadPassages()
	if err != nil {
		return err
	}
	for _, name := range refs {
		if _, passage := passages[name]; passage || slices.Contains(copyOnlyFacts, name) {
			return fmt.Errorf("rule %s: %s reads %s, which only copy may bind", ruleID, field, name)
		}
	}
	return nil
}

func (l *Loader) validateNextStep(step NextStep, known map[string]bool, selectors []string, where string) error {
	if err := toolcontract.RetiredUse(where, step.Tool); err != nil {
		return err
	}
	if strings.TrimSpace(step.Say) == "" {
		return fmt.Errorf("%s: say is required", where)
	}
	if err := checkStepSayBindings(step.Say, where); err != nil {
		return err
	}
	if len(step.Program) > 0 {
		if step.Tool != "" || len(step.Args) > 0 {
			return fmt.Errorf("%s: program stands alone; it cannot combine with tool or args", where)
		}
		for position := range step.Pick {
			if i, err := strconv.Atoi(position); err != nil || i < 1 || i >= len(step.Program) {
				return fmt.Errorf("%s: pick %q is not a word position of the program", where, position)
			}
		}
		if !nativeProgramKnown(step.Program[0]) {
			return fmt.Errorf("%s: %q is not a native program", where, step.Program[0])
		}
	}
	if err := step.validateRecord(); err != nil {
		return fmt.Errorf("%s: %w", where, err)
	}
	for _, i := range step.Operands {
		if i < 1 || i >= len(step.Program) {
			return fmt.Errorf("%s: operand %d is not an argument of the program", where, i)
		}
	}
	if len(step.Probe) > 0 && (len(step.Program) == 0 || step.Probe[0] != step.Program[0]) {
		return fmt.Errorf("%s: probe must check the step's own program", where)
	}
	if err := rejectCopyOnlyFacts(where, "when", step.When); err != nil {
		return err
	}
	if err := l.checkWhen(step.When); err != nil {
		return fmt.Errorf("%s: when: %w", where, err)
	}
	names, err := step.FactReferences()
	if err != nil {
		return fmt.Errorf("%s: %w", where, err)
	}
	for _, name := range names {
		// A fact the rule does not reference is never assembled for it ([OAR-FACT-9]).
		if !known[name] {
			return fmt.Errorf("%s: names %s, which the rule does not reference", where, name)
		}
	}
	for path := range step.Pick {
		if _, dup := step.Args[path]; dup {
			return fmt.Errorf("%s: %s is set by both args and pick", where, path)
		}
	}
	if err := l.checkStepArgPaths(step, selectors, where); err != nil {
		return err
	}
	for i, alternative := range step.Or {
		if err := l.validateNextStep(alternative, known, selectors, fmt.Sprintf("%s.or[%d]", where, i)); err != nil {
			return err
		}
	}
	return nil
}

func (step NextStep) validateRecord() error {
	if step.Record == "" {
		if len(step.Where) > 0 || len(step.Set) > 0 || len(step.Columns) > 0 {
			return errors.New("where, set and columns describe a record step")
		}
		return nil
	}
	if step.Tool != "" || len(step.Args) > 0 || len(step.Program) > 0 || len(step.Probe) > 0 {
		return errors.New("record stands alone; it cannot combine with tool, args, program or probe")
	}
	for column := range step.Pick {
		if _, dup := step.Where[column]; dup {
			return fmt.Errorf("%s is set by both where and pick", column)
		}
	}
	if len(step.Set) > 0 && len(step.Columns) > 0 {
		return errors.New("a record step that writes reads no columns")
	}
	sample := make(map[string]string, len(step.Where)+len(step.Pick))
	for column := range step.Where {
		sample[column] = "1"
	}
	for column := range step.Pick {
		sample[column] = "1"
	}
	columns := slices.Sorted(maps.Keys(sample))
	if len(step.Set) > 0 {
		if _, _, ok := recordrelations.RowStatement(recordrelations.Name(step.Record), step.Set, anyValues(sample)); !ok {
			return fmt.Errorf("no operation of %s writes %v where %v", step.Record, slices.Sorted(maps.Keys(step.Set)), columns)
		}
		return nil
	}
	if rel, ok := recordrelations.Lookup(step.Record); !ok || rel.Database != recordrelations.RecordsDatabase || schema.RecordRead(rel.Name, sample, step.Columns...) == "" {
		return fmt.Errorf("no session record %s is read by %v", step.Record, columns)
	}
	return nil
}

// ErrStepLoadBranch reports a say that would not render true both for a reader
// who must load the call's tool first and for one who already has it.
var ErrStepLoadBranch = errors.New("say must show {{ load }} only inside {% if load %} and {{ call }} whether or not load is set")

// checkStepSayBindings holds say to both renderings: whether a call needs its
// loader depends on the reader, so it is known only at render time.
func checkStepSayBindings(say, where string) error {
	counts, err := oarcore.CountCopyBranches(say, stepLoadBinding)
	if err != nil {
		return fmt.Errorf("%s: say: %w", where, err)
	}
	call, load := counts[stepCallBinding], counts[stepLoadBinding]
	callShown := call.Either > 0 || (call.WhenSet > 0 && call.WhenEmpty > 0)
	if !callShown || load.WhenSet == 0 || load.WhenEmpty > 0 || load.Either > 0 {
		return fmt.Errorf("%s: %w", where, ErrStepLoadBranch)
	}
	return nil
}

// checkStepArgPaths pins every args and pick path to the argument schema of the
// tool that will receive it. Schemas the host did not load skip the check; the
// production catalog view always loads them.
func (l *Loader) checkStepArgPaths(step NextStep, selectors []string, where string) error {
	if l.toolSchemas == nil || len(step.Program) > 0 || step.Record != "" {
		return nil
	}
	paths := make([]string, 0, len(step.Args)+len(step.Pick))
	for path := range step.Args {
		paths = append(paths, path)
	}
	for path := range step.Pick {
		paths = append(paths, path)
	}
	if len(paths) == 0 {
		return nil
	}
	if tool := strings.TrimSpace(step.Tool); tool != "" {
		return l.checkArgPaths(tool, paths, where)
	}
	// A reissue keeps the reader's tool: with selectors, every selected tool
	// must accept the shape; without them, some declared tool must.
	for _, path := range paths {
		if len(selectors) > 0 {
			for _, tool := range selectors {
				if err := l.checkArgPaths(tool, []string{path}, where); err != nil {
					return err
				}
			}
			continue
		}
		if !l.someToolAccepts(path) {
			return fmt.Errorf("%s: no declared tool accepts %s", where, path)
		}
	}
	return nil
}

func (l *Loader) checkArgPaths(tool string, paths []string, where string) error {
	meta, ok := l.toolSchemas.ToolMeta(tool)
	if !ok {
		return fmt.Errorf("%s: %s has no declared argument schema", where, tool)
	}
	accepted := map[string]bool{}
	for _, path := range toolschema.ArgFieldPaths(meta.ArgsSchema) {
		accepted[path] = true
	}
	for _, path := range paths {
		if !accepted[path] {
			return fmt.Errorf("%s: %s does not accept %s", where, tool, path)
		}
	}
	return nil
}

func (l *Loader) someToolAccepts(path string) bool {
	for name := range l.toolSchemas.Tools {
		meta, ok := l.toolSchemas.ToolMeta(name)
		if !ok {
			continue
		}
		for _, accepted := range toolschema.ArgFieldPaths(meta.ArgsSchema) {
			if accepted == path {
				return true
			}
		}
	}
	return false
}

func nativeProgramKnown(name string) bool {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return false
	}
	for _, spec := range catalog.Commands {
		if spec.Name == name {
			return true
		}
	}
	return false
}

// FactReferences returns the facts used by this step's condition,
// messages, commands, and arguments.
func (step NextStep) FactReferences() ([]string, error) {
	var refs []string
	if when := strings.TrimSpace(step.When); when != "" {
		names, err := oarcore.ConditionReferences(when)
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			if _, fact := catalogueFacts[name]; fact {
				refs = append(refs, name)
			}
		}
	}
	templates := append([]string{step.Say, step.Otherwise}, step.Program...)
	templates = append(templates, step.Probe...)
	templates = slices.AppendSeq(templates, maps.Values(step.Where))
	for _, value := range step.Args {
		templates = collectArgTemplates(templates, value)
	}
	for _, value := range step.Set {
		templates = collectArgTemplates(templates, value)
	}
	for _, source := range templates {
		bindings, err := oarcore.ParseCopy(source)
		if err != nil {
			return nil, err
		}
		for _, binding := range bindings {
			if binding.Name != stepCallBinding && binding.Name != stepLoadBinding && binding.Name != stepFolderBinding && binding.Name != stepRecordsBinding {
				refs = append(refs, binding.Name)
			}
		}
	}
	for _, fact := range step.Pick {
		refs = append(refs, fact)
	}
	return refs, nil
}

// ruleFactRefs lists the facts a rule causes the engine to assemble.
func ruleFactRefs(r *Rule) map[string]bool {
	out := map[string]bool{"tool": true}
	for _, name := range r.RequiresFacts {
		out[name] = true
	}
	if names, err := oarcore.ConditionReferences(r.When); err == nil {
		for _, name := range names {
			out[name] = true
		}
	}
	for _, name := range copyRefs(r.Copy) {
		out[name] = true
	}
	return out
}

// StepResolutionOutcome describes how ResolveNextSteps resolved one step path.
type StepResolutionOutcome string

const (
	StepOutcomeEmittedCall      StepResolutionOutcome = "emitted_call"
	StepOutcomeEmittedOtherwise StepResolutionOutcome = "emitted_otherwise"
	StepOutcomeOmitted          StepResolutionOutcome = "omitted"
	StepOutcomeDisabled         StepResolutionOutcome = "disabled"
	StepOutcomeUnselected       StepResolutionOutcome = "unselected"
	// StepOutcomeFactsUnavailable is a step left out because its facts could not be assembled.
	StepOutcomeFactsUnavailable StepResolutionOutcome = "facts_unavailable"
)

// StepResolution records pre-concatenation provenance for one step or alternative.
type StepResolution struct {
	QualifiedRule string
	Anchor        string
	RuleID        string
	BranchPrefix  string
	HasGuard      bool
	GuardApplies  bool
	Reachable     bool
	Outcome       StepResolutionOutcome
	SelectedCalls []toolreach.Call
	RenderedText  string
}

// ResolvedSteps is one occurrence's reachable steps. Err joins the fact
// failures of steps that were omitted because their facts could not be assembled.
type ResolvedSteps struct {
	Text        string
	Calls       []toolreach.Call
	Resolutions []StepResolution
	Err         error
}

// assembleNextStepFacts gathers each step's facts and returns, keyed by branch
// prefix, the steps whose facts could not be assembled. A step with a missing
// fact would read it as absent, so it is omitted rather than resolved.
func assembleNextStepFacts(prefix string, steps []NextStep, gc *GuardContext, failed map[string]error) {
	for i, step := range steps {
		branch := fmt.Sprintf("%s[%d]", prefix, i)
		refs, err := step.FactReferences()
		if err == nil {
			err = AssembleFacts(gc, refs)
		}
		if err != nil {
			failed[branch] = fmt.Errorf("next step %s: %w", branch, err)
			continue
		}
		assembleNextStepFacts(branch+".or", step.Or, gc, failed)
	}
}

// ResolveNextSteps checks a rule's steps against the occurrence's frozen request.
// A step the request cannot reach is left out, or replaced by its Otherwise. A
// step whose facts could not be assembled is left out and reported in Err.
func ResolveNextSteps(ctx context.Context, r *Rule, gc *GuardContext) ResolvedSteps {
	return resolveNextSteps(ctx, newEvalHolder(gc, nil, nil), r, gc)
}

func resolveNextSteps(ctx context.Context, holder *evalHolder, r *Rule, gc *GuardContext) ResolvedSteps {
	var out ResolvedSteps
	if r == nil || r.NextSteps == nil || gc == nil {
		return out
	}
	installed := ActiveRuleBranchRecorder.Load()
	observer := scopedNextStepObserver(ctx, installed, gc)
	var resolutions *[]StepResolution
	if observer != nil || hasActiveNextStepObserver(r, gc) {
		resolutions = &out.Resolutions
	}
	failed := map[string]error{}
	assembleNextStepFacts("steps", r.NextSteps.Steps, gc, failed)
	facts, actErr := holder.activationFor(gc)
	if actErr != nil {
		out.Err = actErr
		return out
	}
	resolver := stepResolver{rule: r, gc: gc, holder: holder, facts: facts, resolutions: resolutions, failed: failed, recorder: selectRuleRecorder(ctx, installed)}
	var sentences []string
	for i, step := range r.NextSteps.Steps {
		text, calls := resolver.resolve(ctx, fmt.Sprintf("steps[%d]", i), i, step)
		if strings.TrimSpace(text) != "" {
			sentences = append(sentences, text)
		}
		out.Calls = append(out.Calls, calls...)
	}
	out.Text = strings.Join(sentences, " ")
	out.Err = resolver.joinedFailures()
	if observer != nil {
		observer(r, out)
	} else if resolutions != nil {
		recordResolvedNextSteps(r, gc, out)
	}
	return out
}

func appendUnselectedAlternatives(r *Rule, parentPrefix string, startIdx int, alts []NextStep, resolutions *[]StepResolution) {
	ruleID := r.Qualified()
	for offset, alt := range alts {
		prefix := fmt.Sprintf("%s.or[%d]", parentPrefix, startIdx+offset)
		*resolutions = append(*resolutions, StepResolution{
			QualifiedRule: ruleID,
			Anchor:        r.Anchor,
			RuleID:        r.ID,
			BranchPrefix:  prefix,
			HasGuard:      strings.TrimSpace(alt.When) != "",
			Outcome:       StepOutcomeUnselected,
		})
		appendUnselectedAlternatives(r, prefix, 0, alt.Or, resolutions)
	}
}

// stepResolver resolves one rule's steps against assembled facts.
type stepResolver struct {
	rule        *Rule
	gc          *GuardContext
	holder      *evalHolder
	facts       map[string]any
	resolutions *[]StepResolution
	failed      map[string]error
	recorder    *RuleBranchRecorder
}

func (sr stepResolver) joinedFailures() error {
	if len(sr.failed) == 0 {
		return nil
	}
	branches := make([]string, 0, len(sr.failed))
	for branch := range sr.failed {
		branches = append(branches, branch)
	}
	sort.Strings(branches)
	errs := make([]error, len(branches))
	for i, branch := range branches {
		errs[i] = sr.failed[branch]
	}
	return errors.Join(errs...)
}

func (sr stepResolver) resolve(ctx context.Context, branchPrefix string, stepIndex int, step NextStep) (string, []toolreach.Call) {
	r, gc, facts, resolutions := sr.rule, sr.gc, sr.facts, sr.resolutions
	ruleID := r.Qualified()
	if _, unavailable := sr.failed[branchPrefix]; unavailable {
		if resolutions != nil {
			*resolutions = append(*resolutions, StepResolution{
				QualifiedRule: ruleID,
				Anchor:        r.Anchor,
				RuleID:        r.ID,
				BranchPrefix:  branchPrefix,
				HasGuard:      strings.TrimSpace(step.When) != "",
				Outcome:       StepOutcomeFactsUnavailable,
			})
			appendUnselectedAlternatives(r, branchPrefix, 0, step.Or, resolutions)
		}
		return "", nil
	}
	hasGuard := strings.TrimSpace(step.When) != ""
	applies, inputs, err := evalCondition(sr.holder, step.When, gc, nil)
	switch {
	case hasGuard && err == nil:
		recordRuleBranch(sr.recorder, ruleID, branchPrefix+".when", stepIndex, gc, applies)
		observeRuleCondition(sr.recorder, ruleID, branchPrefix+".when", step.When, inputs, gc, applies)
	case hasGuard:
		observeRuleError(sr.recorder, ruleID, branchPrefix+".when", step.When, false, gc, err)
	}
	if err != nil || !applies {
		if resolutions != nil {
			*resolutions = append(*resolutions, StepResolution{
				QualifiedRule: ruleID,
				Anchor:        r.Anchor,
				RuleID:        r.ID,
				BranchPrefix:  branchPrefix,
				HasGuard:      hasGuard,
				Outcome:       StepOutcomeDisabled,
			})
			appendUnselectedAlternatives(r, branchPrefix, 0, step.Or, resolutions)
		}
		return "", nil
	}
	if call, built := stepCall(step, gc, facts); built {
		if sequence, reachable := gc.Reach.Sequence(ctx, call); reachable {
			recordRuleBranch(sr.recorder, ruleID, branchPrefix+".reach", stepIndex, gc, true)
			bound := make(map[string]any, len(facts)+2)
			for name, value := range facts {
				bound[name] = value
			}
			bound[stepCallBinding], bound[stepLoadBinding] = sequenceBindings(sequence)
			say := oarcore.RenderCopy(step.Say, bound)
			if resolutions != nil {
				outcome := StepOutcomeOmitted
				var selected []toolreach.Call
				rendered := ""
				if strings.TrimSpace(say) != "" {
					outcome = StepOutcomeEmittedCall
					selected = slices.Clone(sequence)
					rendered = say
				}
				*resolutions = append(*resolutions, StepResolution{
					QualifiedRule: ruleID,
					Anchor:        r.Anchor,
					RuleID:        r.ID,
					BranchPrefix:  branchPrefix,
					HasGuard:      hasGuard,
					GuardApplies:  true,
					Reachable:     true,
					Outcome:       outcome,
					SelectedCalls: selected,
					RenderedText:  rendered,
				})
				appendUnselectedAlternatives(r, branchPrefix, 0, step.Or, resolutions)
			}
			return say, sequence
		}
	}
	recordRuleBranch(sr.recorder, ruleID, branchPrefix+".reach", stepIndex, gc, false)
	parentIdx := -1
	if resolutions != nil {
		parentIdx = len(*resolutions)
		*resolutions = append(*resolutions, StepResolution{
			QualifiedRule: ruleID,
			Anchor:        r.Anchor,
			RuleID:        r.ID,
			BranchPrefix:  branchPrefix,
			HasGuard:      hasGuard,
			GuardApplies:  true,
			Outcome:       StepOutcomeOmitted,
		})
	}
	for j, alternative := range step.Or {
		if text, calls := sr.resolve(ctx, fmt.Sprintf("%s.or[%d]", branchPrefix, j), stepIndex, alternative); strings.TrimSpace(text) != "" {
			if resolutions != nil {
				appendUnselectedAlternatives(r, branchPrefix, j+1, step.Or[j+1:], resolutions)
			}
			return text, calls
		}
	}
	otherwise := oarcore.RenderCopy(step.Otherwise, facts)
	if resolutions != nil && strings.TrimSpace(otherwise) != "" {
		(*resolutions)[parentIdx].Outcome = StepOutcomeEmittedOtherwise
		(*resolutions)[parentIdx].RenderedText = otherwise
	}
	return otherwise, nil
}

// sequenceBindings returns the step's own call text and, when the reader must
// load its tool first, the loader call text.
func sequenceBindings(sequence []toolreach.Call) (call, load string) {
	call = sequence[len(sequence)-1].Text()
	if len(sequence) == 2 {
		load = sequence[0].Text()
	}
	return call, load
}

// stepCall builds the step's call. It reports false for a complete call or a
// program missing a value, which the reader could not submit as written.
func stepCall(step NextStep, gc *GuardContext, facts map[string]any) (toolreach.Call, bool) {
	if step.Record != "" {
		return recordCall(step, gc, facts)
	}
	if len(step.Program) > 0 {
		bound := map[string]any{stepFolderBinding: gc.Reach.FolderDatabase(), stepRecordsBinding: gc.Reach.RecordsOperand()}
		maps.Copy(bound, facts)
		facts = bound
		words, ok := renderProgramWords(step.Program, facts)
		if !ok {
			return toolreach.Call{}, false
		}
		for position, fact := range step.Pick {
			i, err := strconv.Atoi(position)
			value, ok := firstListValue(facts[fact])
			if err != nil || i < 1 || i >= len(words) || !ok || value == nil || strings.TrimSpace(fmt.Sprint(value)) == "" {
				return toolreach.Call{}, false
			}
			words[i] = fmt.Sprint(value)
		}
		call, ok := toolreach.ProgramCallWithOperands(words, step.Operands)
		if !ok {
			return toolreach.Call{}, false
		}
		if len(step.Probe) > 0 {
			probe, ok := renderProgramWords(step.Probe, facts)
			if !ok {
				return toolreach.Call{}, false
			}
			call = call.WithProbe(probe...)
		}
		call.Partial = !step.Complete
		return call, true
	}
	call := toolreach.Call{Tool: step.Tool, Partial: !step.Complete}
	if call.Tool == "" {
		// A reissue keeps the reader's other arguments, which the host does not repeat.
		call.Tool, call.Partial = gc.Invocation.Tool, true
	}
	missing := false
	for _, path := range sortedStepPaths(step.Args) {
		if value, ok := resolveStepArg(step.Args[path], facts); ok {
			setStepArg(&call, path, value)
		} else {
			missing = true
		}
	}
	for _, path := range sortedStepPaths(step.Pick) {
		if value, ok := firstListValue(facts[step.Pick[path]]); ok {
			setStepArg(&call, path, value)
		} else {
			missing = true
		}
	}
	if missing {
		if step.Complete {
			return toolreach.Call{}, false
		}
		call.Partial = true
	}
	return call, true
}

func anyValues(in map[string]string) map[string]any {
	out := make(map[string]any, len(in))
	for name, value := range in {
		out[name] = value
	}
	return out
}

// recordCall reads or writes the step's record in the database this turn addresses.
func recordCall(step NextStep, gc *GuardContext, facts map[string]any) (toolreach.Call, bool) {
	where := make(map[string]string, len(step.Where)+len(step.Pick))
	for column, source := range step.Where {
		if where[column] = oarcore.RenderCopy(source, facts); where[column] == "" {
			return toolreach.Call{}, false
		}
	}
	for column, fact := range step.Pick {
		value, ok := firstListValue(facts[fact])
		if !ok || value == nil || strings.TrimSpace(fmt.Sprint(value)) == "" {
			return toolreach.Call{}, false
		}
		where[column] = fmt.Sprint(value)
	}
	if len(step.Set) > 0 {
		set := make(map[string]any, len(step.Set))
		for column, source := range step.Set {
			value, ok := resolveStepArg(source, facts)
			if !ok {
				return toolreach.Call{}, false
			}
			set[column] = value
		}
		statement, operation, ok := recordrelations.RowStatement(recordrelations.Name(step.Record), set, anyValues(where))
		if !ok {
			return toolreach.Call{}, false
		}
		call, ok := gc.Reach.RecordWrite(operation, statement)
		call.Partial = !step.Complete
		return call, ok
	}
	return gc.Reach.RecordCall(schema.RecordRead(recordrelations.Name(step.Record), where, step.Columns...))
}

// renderProgramWords renders each word; a word that renders empty leaves no program.
func renderProgramWords(sources []string, facts map[string]any) ([]string, bool) {
	words := make([]string, len(sources))
	for i, source := range sources {
		words[i] = oarcore.RenderCopy(source, facts)
		if words[i] == "" {
			return nil, false
		}
	}
	return words, true
}

// resolveStepArg keeps a whole-value binding's type and interpolates nested maps and slices.
func resolveStepArg(value any, facts map[string]any) (any, bool) {
	switch typed := value.(type) {
	case string:
		if bindings, err := oarcore.ParseCopy(typed); err == nil && len(bindings) == 1 {
			if strings.TrimSpace(typed) == "{{ "+bindings[0].Name+" }}" {
				raw, present := facts[bindings[0].Name]
				if !present || raw == "" {
					return nil, false
				}
				return raw, true
			}
		}
		rendered := oarcore.RenderCopy(typed, facts)
		return rendered, rendered != ""
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			resolved, ok := resolveStepArg(item, facts)
			if !ok {
				return nil, false
			}
			out[i] = resolved
		}
		return out, true
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, item := range typed {
			resolved, ok := resolveStepArg(item, facts)
			if !ok {
				return nil, false
			}
			out[k] = resolved
		}
		return out, true
	default:
		return value, value != nil
	}
}

func collectArgTemplates(dst []string, value any) []string {
	switch typed := value.(type) {
	case string:
		return append(dst, typed)
	case []any:
		for _, item := range typed {
			dst = collectArgTemplates(dst, item)
		}
	case map[string]any:
		for _, item := range typed {
			dst = collectArgTemplates(dst, item)
		}
	}
	return dst
}

func sortedStepPaths[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for path := range m {
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}

func setStepArg(call *toolreach.Call, path string, value any) {
	if call.Args == nil {
		call.Args = map[string]any{}
	}
	conditions.DotPathSet(call.Args, path, value)
}

func firstListValue(v any) (any, bool) {
	switch list := v.(type) {
	case []string:
		if len(list) > 0 {
			return list[0], true
		}
	case []any:
		if len(list) > 0 {
			return list[0], true
		}
	}
	return nil, false
}

const (
	// PolicyRuleDetailKey names the qualified OAR rule ID attached to refusal feedback details.
	PolicyRuleDetailKey = "policy_rule"
	// PolicyAnchorDetailKey names the OAR anchor attached to refusal feedback details.
	PolicyAnchorDetailKey = "policy_anchor"
)

// NextCallsDetails adds a decision's next calls to the details a refusal reports.
func NextCallsDetails(details, decisionData map[string]any) map[string]any {
	calls, present := decisionData[api.ToolFeedbackNextCalls]
	if !present {
		return details
	}
	merged := make(map[string]any, len(details)+1)
	for key, value := range details {
		merged[key] = value
	}
	merged[api.ToolFeedbackNextCalls] = calls
	return merged
}

// PolicyDecisionDetails attaches policy_rule, policy_anchor, and next_calls to refusal details.
func PolicyDecisionDetails(anchor, rule string, details, decisionData map[string]any) map[string]any {
	base := NextCallsDetails(details, decisionData)
	anchor = strings.TrimSpace(anchor)
	rule = strings.TrimSpace(rule)
	if anchor == "" && rule == "" {
		return base
	}
	merged := make(map[string]any, len(base)+2)
	for key, value := range base {
		merged[key] = value
	}
	if rule != "" {
		merged[PolicyRuleDetailKey] = rule
	}
	if anchor != "" {
		merged[PolicyAnchorDetailKey] = anchor
	}
	return merged
}

// CanCallFacts lists the generated can_<tool> facts, which the frozen request answers.
func CanCallFacts() []string {
	return slices.Sorted(maps.Keys(generatedCanCallFactKeys))
}
