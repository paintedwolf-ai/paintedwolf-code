package oar

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcore"
)

// AssemblyOptions controls completeness checks during host-fact binding assembly.
//
// RequireComplete enforces the closed contract: every fact and observation function
// declared in the resolved environment must have bindings covering all applicable anchors.
// When RequireComplete is false (interim migration mode while unmigrated producers remain),
// every registered binding is still strictly validated for declaration membership, type
// parity, metadata validity, and disjoint applicability, and any names listed in
// RequiredFacts or RequiredFunctions must be completely covered.
type AssemblyOptions struct {
	RequireComplete   bool
	RequiredFacts     []string
	RequiredFunctions []string
	// RequiredFactAnchors specifies per-fact required anchors (for example, anchor-scoped
	// review details that apply only at tool.rejected). Every named fact must exist in the
	// resolved environment and have bindings covering each of its required anchors.
	RequiredFactAnchors map[string][]string
	// RequiredAnchors narrows completeness checks to specific anchors when non-empty.
	// When empty, every declared anchor in the resolved environment must be covered.
	RequiredAnchors []string
}

// BindingSet is an immutable, validated set of OAR fact and observation-function bindings
// resolved against one specific oarcore.Environment.
type BindingSet struct {
	env           *oarcore.Environment
	anchors       map[string]bool
	sortedAnchors []string
	facts         map[string][]BindingRegistration
	functions     map[string][]BindingRegistration
	sources       map[string]bool
}

// ResolvedBindingEnvironment pairs a closed OAR environment with its validated binding set.
type ResolvedBindingEnvironment struct {
	Env      *oarcore.Environment
	Bindings *BindingSet
}

// ResolveBindingEnvironment resolves d.Environment() and validates regs against it.
// Custom conformance declarations can call this directly without touching InstalledEngineDeclaration.
func (d *EngineDeclaration) ResolveBindingEnvironment(regs []BindingRegistration, opts AssemblyOptions) (*ResolvedBindingEnvironment, error) {
	env, err := d.Environment()
	if err != nil {
		return nil, err
	}
	bindings, err := AssembleBindings(env, regs, opts)
	if err != nil {
		return nil, err
	}
	return &ResolvedBindingEnvironment{Env: env, Bindings: bindings}, nil
}

// AssembleBindings validates and indexes typed host-fact and observation-function bindings
// against env. It never reads process-global installed declarations.
func AssembleBindings(env *oarcore.Environment, regs []BindingRegistration, opts AssemblyOptions) (*BindingSet, error) {
	if env == nil {
		return nil, fmt.Errorf("oar binding assembly: nil environment")
	}
	anchors, sortedAnchors := declaredEnvironmentAnchors(env)
	set := &BindingSet{
		env:           env,
		anchors:       anchors,
		sortedAnchors: sortedAnchors,
		facts:         make(map[string][]BindingRegistration),
		functions:     make(map[string][]BindingRegistration),
		sources:       make(map[string]bool),
	}
	for _, raw := range regs {
		reg, err := set.validateRegistration(raw)
		if err != nil {
			return nil, err
		}
		if err := set.addRegistration(reg); err != nil {
			return nil, err
		}
	}
	if err := set.validateCompleteness(opts); err != nil {
		return nil, err
	}
	return set, nil
}

// Environment returns the closed OAR environment this BindingSet was validated against.
func (s *BindingSet) Environment() *oarcore.Environment {
	if s == nil {
		return nil
	}
	return s.env
}

// FactBindings returns a copy of the registered bindings for a declared fact name.
func (s *BindingSet) FactBindings(name string) []BindingRegistration {
	if s == nil {
		return nil
	}
	return slices.Clone(s.facts[name])
}

// FunctionBindings returns a copy of the registered bindings for a declared function name.
func (s *BindingSet) FunctionBindings(name string) []BindingRegistration {
	if s == nil {
		return nil
	}
	return slices.Clone(s.functions[name])
}

// CallFunction invokes the registered observation function for name in evalCtx.
func (s *BindingSet) CallFunction(name string, evalCtx EvaluationContext, arg any) (any, error) {
	if s == nil {
		return nil, fmt.Errorf("oar binding set: nil binding set")
	}
	evalCtx.Anchor = s.normalizeAnchor(evalCtx.Anchor)
	reg, err := s.selectFunctionBinding(name, evalCtx)
	if err != nil {
		return nil, err
	}
	if reg.Function == nil {
		return nil, fmt.Errorf("oar function binding %s: nil handler", name)
	}
	return reg.Function(evalCtx, arg)
}

func (s *BindingSet) hasSourceSymbol(symbol string) bool {
	return s != nil && s.sources[symbol]
}

func declaredEnvironmentAnchors(env *oarcore.Environment) (map[string]bool, []string) {
	anchors := make(map[string]bool, len(env.Anchors)+len(env.HostAnchors))
	for _, local := range env.Anchors {
		anchors[local] = true
	}
	for local := range env.HostAnchors {
		anchors[local] = true
	}
	sorted := make([]string, 0, len(anchors))
	for local := range anchors {
		sorted = append(sorted, local)
	}
	sort.Strings(sorted)
	return anchors, sorted
}

func (s *BindingSet) normalizeAnchor(anchor string) string {
	anchor = strings.TrimSpace(anchor)
	if anchor == "" {
		return ""
	}
	if local, ok := s.env.Anchors[anchor]; ok {
		return local
	}
	return anchor
}

func (s *BindingSet) declaresAnchor(anchor string) bool {
	return s.anchors[s.normalizeAnchor(anchor)]
}

func (s *BindingSet) validateRegistration(raw BindingRegistration) (BindingRegistration, error) {
	reg := raw
	reg.Name = strings.TrimSpace(reg.Name)
	if reg.Name == "" {
		return BindingRegistration{}, fmt.Errorf("oar binding assembly: empty binding name")
	}
	if err := validateBindingMetadata(reg); err != nil {
		return BindingRegistration{}, err
	}
	anchors, err := s.normalizeApplicabilityAnchors(reg)
	if err != nil {
		return BindingRegistration{}, err
	}
	reg.Applicability.Anchors = anchors
	reg.Applicability.EventKinds = normalizeUniqueStrings(reg.Applicability.EventKinds)
	roles, err := normalizeSessionRoles(reg.Name, reg.Applicability.SessionRoles)
	if err != nil {
		return BindingRegistration{}, err
	}
	reg.Applicability.SessionRoles = roles

	switch reg.Kind {
	case BindingKindFact:
		decl, ok := s.env.Facts[reg.Name]
		if !ok {
			if _, isFn := s.env.Functions[reg.Name]; isFn {
				return BindingRegistration{}, fmt.Errorf("oar binding %s: declared as observation function, not scalar fact", reg.Name)
			}
			return BindingRegistration{}, fmt.Errorf("oar binding %s: undeclared fact in environment", reg.Name)
		}
		if reg.FactType != decl.Type {
			return BindingRegistration{}, fmt.Errorf("oar binding %s: type mismatch: binding has %s, environment declares %s", reg.Name, reg.FactType, decl.Type)
		}
	case BindingKindFunction:
		decl, ok := s.env.Functions[reg.Name]
		if !ok {
			if _, isFact := s.env.Facts[reg.Name]; isFact {
				return BindingRegistration{}, fmt.Errorf("oar binding %s: declared as scalar fact, not observation function", reg.Name)
			}
			return BindingRegistration{}, fmt.Errorf("oar binding %s: undeclared observation function in environment", reg.Name)
		}
		if reg.FunctionSig != decl.Sig {
			return BindingRegistration{}, fmt.Errorf("oar binding %s: signature mismatch: binding has (%s) -> %s, environment declares (%s) -> %s",
				reg.Name, reg.FunctionSig.Arg, reg.FunctionSig.Ret, decl.Sig.Arg, decl.Sig.Ret)
		}
		if reg.Capture != CaptureFunction {
			return BindingRegistration{}, fmt.Errorf("oar binding %s: observation function must use capture point %q, got %q", reg.Name, CaptureFunction, reg.Capture)
		}
		if reg.Function == nil {
			return BindingRegistration{}, fmt.Errorf("oar binding %s: observation function requires non-nil handler", reg.Name)
		}
	default:
		return BindingRegistration{}, fmt.Errorf("oar binding %s: unknown binding kind %q", reg.Name, reg.Kind)
	}
	return reg, nil
}

func validateBindingMetadata(reg BindingRegistration) error {
	if strings.TrimSpace(reg.Source.Symbol) == "" {
		return fmt.Errorf("oar binding %s: source symbol is required", reg.Name)
	}
	if !validFactSourceKinds[reg.Source.Kind] {
		return fmt.Errorf("oar binding %s: invalid source kind %q", reg.Name, reg.Source.Kind)
	}
	if !validCapturePoints[reg.Capture] {
		return fmt.Errorf("oar binding %s: invalid capture point %q", reg.Name, reg.Capture)
	}
	if !validAbsenceSemantics[reg.Absence] {
		return fmt.Errorf("oar binding %s: invalid absence semantics %q", reg.Name, reg.Absence)
	}
	if !reg.Authority.valid() {
		return fmt.Errorf("oar binding %s: invalid authority %s", reg.Name, reg.Authority)
	}
	return nil
}

func (s *BindingSet) normalizeApplicabilityAnchors(reg BindingRegistration) ([]string, error) {
	if reg.Applicability.AllApplicableAnchors {
		if len(reg.Applicability.Anchors) > 0 {
			return nil, fmt.Errorf("oar binding %s: cannot specify both AllApplicableAnchors and explicit anchors", reg.Name)
		}
		return nil, nil
	}
	if len(reg.Applicability.Anchors) == 0 {
		return nil, fmt.Errorf("oar binding %s: applicability must declare anchors or set AllApplicableAnchors", reg.Name)
	}
	seen := make(map[string]bool, len(reg.Applicability.Anchors))
	out := make([]string, 0, len(reg.Applicability.Anchors))
	for _, raw := range reg.Applicability.Anchors {
		local := s.normalizeAnchor(raw)
		if local == "" || !s.anchors[local] {
			return nil, fmt.Errorf("oar binding %s: undeclared anchor %q", reg.Name, raw)
		}
		if !seen[local] {
			seen[local] = true
			out = append(out, local)
		}
	}
	sort.Strings(out)
	return out, nil
}

func normalizeSessionRoles(name string, roles []string) ([]string, error) {
	if len(roles) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(roles))
	out := make([]string, 0, len(roles))
	for _, raw := range roles {
		role := strings.TrimSpace(raw)
		if !validSessionRoles[role] {
			return nil, fmt.Errorf("oar binding %s: invalid session role %q", name, raw)
		}
		if !seen[role] {
			seen[role] = true
			out = append(out, role)
		}
	}
	sort.Strings(out)
	return out, nil
}

func normalizeUniqueStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, raw := range items {
		item := strings.TrimSpace(raw)
		if item == "" || seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	sort.Strings(out)
	return out
}

func (s *BindingSet) addRegistration(reg BindingRegistration) error {
	target := s.facts
	if reg.Kind == BindingKindFunction {
		target = s.functions
	}
	for _, existing := range target[reg.Name] {
		if applicabilitiesOverlap(existing.Applicability, reg.Applicability, s.sortedAnchors) {
			return fmt.Errorf("oar binding %s: overlapping applicability between %s and %s", reg.Name, existing.Source.Symbol, reg.Source.Symbol)
		}
	}
	target[reg.Name] = append(target[reg.Name], reg)
	s.sources[reg.Source.Symbol] = true
	return nil
}

func applicabilitiesOverlap(a, b FactApplicability, allAnchors []string) bool {
	if !anchorsOverlap(a, b, allAnchors) {
		return false
	}
	if !dimensionOverlaps(a.EventKinds, b.EventKinds) {
		return false
	}
	return dimensionOverlaps(a.SessionRoles, b.SessionRoles)
}

func anchorsOverlap(a, b FactApplicability, allAnchors []string) bool {
	if a.AllApplicableAnchors && b.AllApplicableAnchors {
		return len(allAnchors) > 0
	}
	if a.AllApplicableAnchors {
		return len(b.Anchors) > 0
	}
	if b.AllApplicableAnchors {
		return len(a.Anchors) > 0
	}
	return slicesOverlap(a.Anchors, b.Anchors)
}

func dimensionOverlaps(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return true
	}
	return slicesOverlap(a, b)
}

func slicesOverlap(a, b []string) bool {
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}

func (s *BindingSet) validateCompleteness(opts AssemblyOptions) error {
	requiredAnchors, err := s.resolveRequiredAnchors(opts.RequiredAnchors)
	if err != nil {
		return err
	}
	if opts.RequireComplete {
		for _, name := range s.sortedDeclaredFactNames() {
			if err := s.checkCovered(BindingKindFact, name, requiredAnchors); err != nil {
				return err
			}
		}
		for _, name := range s.sortedDeclaredFunctionNames() {
			if err := s.checkCovered(BindingKindFunction, name, requiredAnchors); err != nil {
				return err
			}
		}
		return nil
	}
	for _, name := range opts.RequiredFacts {
		if _, ok := s.env.Facts[name]; !ok {
			return fmt.Errorf("oar binding assembly: required fact %s is not declared in environment", name)
		}
		if err := s.checkCovered(BindingKindFact, name, requiredAnchors); err != nil {
			return err
		}
	}
	factAnchorNames := make([]string, 0, len(opts.RequiredFactAnchors))
	for name := range opts.RequiredFactAnchors {
		factAnchorNames = append(factAnchorNames, name)
	}
	sort.Strings(factAnchorNames)
	for _, name := range factAnchorNames {
		if _, ok := s.env.Facts[name]; !ok {
			return fmt.Errorf("oar binding assembly: required fact %s is not declared in environment", name)
		}
		anchors, err := s.resolveRequiredAnchors(opts.RequiredFactAnchors[name])
		if err != nil {
			return err
		}
		if err := s.checkCovered(BindingKindFact, name, anchors); err != nil {
			return err
		}
	}
	for _, name := range opts.RequiredFunctions {
		if _, ok := s.env.Functions[name]; !ok {
			return fmt.Errorf("oar binding assembly: required function %s is not declared in environment", name)
		}
		if err := s.checkCovered(BindingKindFunction, name, requiredAnchors); err != nil {
			return err
		}
	}
	return nil
}

func (s *BindingSet) resolveRequiredAnchors(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return s.sortedAnchors, nil
	}
	out := make([]string, 0, len(raw))
	for _, anchor := range raw {
		local := s.normalizeAnchor(anchor)
		if !s.anchors[local] {
			return nil, fmt.Errorf("oar binding assembly: required anchor %q is not declared in environment", anchor)
		}
		if !slices.Contains(out, local) {
			out = append(out, local)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (s *BindingSet) checkCovered(kind BindingKind, name string, requiredAnchors []string) error {
	var regs []BindingRegistration
	if kind == BindingKindFunction {
		regs = s.functions[name]
	} else {
		regs = s.facts[name]
	}
	if len(regs) == 0 {
		return fmt.Errorf("oar binding assembly: missing binding for declared %s %s", kind, name)
	}
	for _, anchor := range requiredAnchors {
		if !regsCoverAnchor(regs, anchor) {
			return fmt.Errorf("oar binding assembly: %s %s has uncovered applicable anchor %s", kind, name, anchor)
		}
	}
	return nil
}

func regsCoverAnchor(regs []BindingRegistration, anchor string) bool {
	coveredAllRoles := false
	coveredRoles := make(map[string]bool)
	for _, reg := range regs {
		if !reg.Applicability.AllApplicableAnchors && !slices.Contains(reg.Applicability.Anchors, anchor) {
			continue
		}
		if len(reg.Applicability.SessionRoles) == 0 {
			coveredAllRoles = true
			break
		}
		for _, role := range reg.Applicability.SessionRoles {
			coveredRoles[role] = true
		}
	}
	if coveredAllRoles {
		return true
	}
	return coveredRoles[SessionRoleCoordinator] && coveredRoles[SessionRoleWorker]
}

func (s *BindingSet) selectFactBinding(name string, evalCtx EvaluationContext) (BindingRegistration, error) {
	regs := s.facts[name]
	if len(regs) == 0 {
		return BindingRegistration{}, fmt.Errorf("oar binding %s: no registered binding", name)
	}
	return selectMatchingBinding(name, regs, evalCtx)
}

func (s *BindingSet) selectFunctionBinding(name string, evalCtx EvaluationContext) (BindingRegistration, error) {
	regs := s.functions[name]
	if len(regs) == 0 {
		return BindingRegistration{}, fmt.Errorf("oar function binding %s: no registered binding", name)
	}
	return selectMatchingBinding(name, regs, evalCtx)
}

func selectMatchingBinding(name string, regs []BindingRegistration, evalCtx EvaluationContext) (BindingRegistration, error) {
	var matched []BindingRegistration
	for _, reg := range regs {
		if matchesEvaluationContext(reg.Applicability, evalCtx) {
			matched = append(matched, reg)
		}
	}
	if len(matched) == 0 {
		return BindingRegistration{}, fmt.Errorf("oar binding %s: not applicable at anchor %s (event=%q, role=%q)",
			name, evalCtx.Anchor, evalCtx.EventKind, evalCtx.SessionRole)
	}
	if len(matched) > 1 {
		return BindingRegistration{}, fmt.Errorf("oar binding %s: ambiguous bindings at anchor %s", name, evalCtx.Anchor)
	}
	return matched[0], nil
}

func matchesEvaluationContext(app FactApplicability, evalCtx EvaluationContext) bool {
	if evalCtx.Anchor == "" {
		if !app.AllApplicableAnchors || len(app.Anchors) > 0 || len(app.EventKinds) > 0 {
			return false
		}
		if len(app.SessionRoles) > 0 {
			return evalCtx.SessionRole != "" && slices.Contains(app.SessionRoles, evalCtx.SessionRole)
		}
		return true
	}
	if !app.AllApplicableAnchors && !slices.Contains(app.Anchors, evalCtx.Anchor) {
		return false
	}
	if len(app.EventKinds) > 0 && !slices.Contains(app.EventKinds, evalCtx.EventKind) {
		return false
	}
	if len(app.SessionRoles) > 0 && !slices.Contains(app.SessionRoles, evalCtx.SessionRole) {
		return false
	}
	return true
}

func (s *BindingSet) sortedFactNames() []string {
	names := make([]string, 0, len(s.facts))
	for name := range s.facts {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (s *BindingSet) sortedDeclaredFactNames() []string {
	names := make([]string, 0, len(s.env.Facts))
	for name := range s.env.Facts {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (s *BindingSet) sortedDeclaredFunctionNames() []string {
	names := make([]string, 0, len(s.env.Functions))
	for name := range s.env.Functions {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
