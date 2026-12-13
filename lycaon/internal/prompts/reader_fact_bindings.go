package prompts

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// ReaderScalarKey is a typed identifier for one scalar Reader fact declared in reader-facts.yaml.
type ReaderScalarKey[T any] struct {
	Name string
	Type string
}

// Read extracts a typed scalar value from a rendered Reader facts/vars map.
func (k ReaderScalarKey[T]) Read(vars map[string]any) (T, bool) {
	var zero T
	if vars == nil {
		return zero, false
	}
	if root, sub, hasDot := strings.Cut(k.Name, "."); hasDot && !strings.Contains(sub, ".") {
		nested, ok := vars[root].(map[string]any)
		if !ok {
			return zero, false
		}
		v, ok := nested[sub].(T)
		return v, ok
	}
	v, ok := vars[k.Name].(T)
	return v, ok
}

// ReaderFamilyKey is a typed member accessor for one Reader family declared in reader-facts.yaml.
type ReaderFamilyKey[T any] struct {
	Pattern string
	Prefix  string
	Nested  bool
	Over    string
	Type    string
}

// ReadMember extracts a typed family member value from a rendered Reader facts/vars map.
func (k ReaderFamilyKey[T]) ReadMember(vars map[string]any, member string) (T, bool) {
	var zero T
	if vars == nil || strings.TrimSpace(member) == "" {
		return zero, false
	}
	if k.Nested {
		if m, ok := vars[k.Prefix].(map[string]T); ok {
			v, exists := m[member]
			return v, exists
		}
		if m, ok := vars[k.Prefix].(map[string]any); ok {
			v, exists := m[member].(T)
			return v, exists
		}
		return zero, false
	}
	v, ok := vars[k.Prefix+member].(T)
	return v, ok
}

// ReaderFactSourceKind classifies the underlying observation source for a Reader fact.
type ReaderFactSourceKind string

const (
	ReaderSourceSession ReaderFactSourceKind = "session_observation"
	ReaderSourceCatalog ReaderFactSourceKind = "catalog_property"
	ReaderSourceDerived ReaderFactSourceKind = "pure_derivation"
	ReaderSourceSurface ReaderFactSourceKind = "surface_definition"
)

var validReaderSourceKinds = map[ReaderFactSourceKind]bool{
	ReaderSourceSession: true,
	ReaderSourceCatalog: true,
	ReaderSourceDerived: true,
	ReaderSourceSurface: true,
}

// ReaderFactSource identifies the compiled Go symbol and semantic kind that produces a Reader fact.
type ReaderFactSource struct {
	Symbol      string
	Kind        ReaderFactSourceKind
	Description string
}

// Reader role vocabulary for conditional Reader applicability.
const (
	ReaderRoleCoordinator = "coordinator"
	ReaderRoleWorker      = "worker"
)

var validReaderRoles = map[string]bool{
	ReaderRoleCoordinator: true,
	ReaderRoleWorker:      true,
}

// ReaderApplicability specifies which Reader roles a binding applies to.
type ReaderApplicability struct {
	AllRoles bool
	Roles    []string
}

// ReaderCapturePoint identifies when a Reader observation is captured.
type ReaderCapturePoint string

const (
	ReaderCaptureRequestSnapshot   ReaderCapturePoint = "request_snapshot"
	ReaderCaptureCatalogProjection ReaderCapturePoint = "catalog_projection"
)

var validReaderCapturePoints = map[ReaderCapturePoint]bool{
	ReaderCaptureRequestSnapshot:   true,
	ReaderCaptureCatalogProjection: true,
}

// ReaderAbsenceSemantics specifies how an absent Reader observation behaves.
type ReaderAbsenceSemantics string

const (
	ReaderAbsenceZeroDefault          ReaderAbsenceSemantics = "zero_default"
	ReaderAbsenceExplicitZeroDistinct ReaderAbsenceSemantics = "explicit_zero_distinct"
	ReaderAbsenceRequired             ReaderAbsenceSemantics = "required"
)

var validReaderAbsenceSemantics = map[ReaderAbsenceSemantics]bool{
	ReaderAbsenceZeroDefault:          true,
	ReaderAbsenceExplicitZeroDistinct: true,
	ReaderAbsenceRequired:             true,
}

// ReaderFactAuthority ranks write precedence for Reader bindings.
type ReaderFactAuthority int

const (
	ReaderAuthorityDerived ReaderFactAuthority = 1
	ReaderAuthoritySession ReaderFactAuthority = 2
	ReaderAuthorityCatalog ReaderFactAuthority = 3
)

func (a ReaderFactAuthority) valid() bool {
	return a == ReaderAuthorityDerived || a == ReaderAuthoritySession || a == ReaderAuthorityCatalog
}

// String returns the stable textual name of a ReaderFactAuthority.
func (a ReaderFactAuthority) String() string {
	switch a {
	case ReaderAuthorityDerived:
		return "derived"
	case ReaderAuthoritySession:
		return "session"
	case ReaderAuthorityCatalog:
		return "catalog"
	default:
		return fmt.Sprintf("unknown(%d)", int(a))
	}
}

// ReaderBindingKind distinguishes scalar bindings from family bindings.
type ReaderBindingKind string

const (
	ReaderBindingScalar ReaderBindingKind = "scalar"
	ReaderBindingFamily ReaderBindingKind = "family"
)

// ReaderBindingRegistration is one typed Reader scalar or family binding submitted to assembly.
type ReaderBindingRegistration struct {
	Kind          ReaderBindingKind
	Name          string // scalar name or family pattern
	Type          string
	Over          string // family domain when Kind == ReaderBindingFamily
	Source        ReaderFactSource
	Applicability ReaderApplicability
	Capture       ReaderCapturePoint
	Absence       ReaderAbsenceSemantics
	Authority     ReaderFactAuthority
}

// NewReaderScalarBinding constructs a ReaderBindingRegistration from a generated ReaderScalarKey.
func NewReaderScalarBinding[T any](
	key ReaderScalarKey[T],
	source ReaderFactSource,
	applicability ReaderApplicability,
	capture ReaderCapturePoint,
	absence ReaderAbsenceSemantics,
	authority ReaderFactAuthority,
) ReaderBindingRegistration {
	return ReaderBindingRegistration{
		Kind:          ReaderBindingScalar,
		Name:          key.Name,
		Type:          key.Type,
		Source:        source,
		Applicability: applicability,
		Capture:       capture,
		Absence:       absence,
		Authority:     authority,
	}
}

// NewReaderFamilyBinding constructs a ReaderBindingRegistration from a generated ReaderFamilyKey.
func NewReaderFamilyBinding[T any](
	key ReaderFamilyKey[T],
	source ReaderFactSource,
	applicability ReaderApplicability,
	capture ReaderCapturePoint,
	absence ReaderAbsenceSemantics,
	authority ReaderFactAuthority,
) ReaderBindingRegistration {
	return ReaderBindingRegistration{
		Kind:          ReaderBindingFamily,
		Name:          key.Pattern,
		Type:          key.Type,
		Over:          key.Over,
		Source:        source,
		Applicability: applicability,
		Capture:       capture,
		Absence:       absence,
		Authority:     authority,
	}
}

// ReaderAssemblyOptions controls completeness checks during Reader binding assembly.
//
// RequireComplete enforces the closed final contract: every scalar and every family in
// vocab must have bindings covering both coordinator and worker roles. When RequireComplete
// is false (interim migration mode while unmigrated producers remain), every registered
// binding is still strictly validated and all names in RequiredScalars/RequiredFamilies
// must be completely covered.
type ReaderAssemblyOptions struct {
	RequireComplete  bool
	RequiredScalars  []string
	RequiredFamilies []string
	HostConsumers    []ReaderHostConsumer
}

// ReaderBindingSet is an immutable, validated set of Reader bindings resolved against
// one specific ReaderFactVocabulary (derived from reader-facts.yaml + effective catalog).
type ReaderBindingSet struct {
	vocab               ReaderFactVocabulary
	familyByPat         map[string]ReaderFactFamilySpec
	scalars             map[string][]ReaderBindingRegistration
	families            map[string][]ReaderBindingRegistration
	sources             map[string]bool
	hostConsumers       []ReaderHostConsumer
	hostConsumersByFact map[string][]ReaderHostConsumer
}

// AssembleReaderBindings validates and indexes typed Reader bindings against vocab.
func AssembleReaderBindings(
	vocab ReaderFactVocabulary,
	regs []ReaderBindingRegistration,
	opts ReaderAssemblyOptions,
) (*ReaderBindingSet, error) {
	familyByPat := make(map[string]ReaderFactFamilySpec, len(vocab.Families))
	for _, fam := range vocab.Families {
		familyByPat[fam.Pattern] = fam
	}
	set := &ReaderBindingSet{
		vocab:       vocab,
		familyByPat: familyByPat,
		scalars:     make(map[string][]ReaderBindingRegistration),
		families:    make(map[string][]ReaderBindingRegistration),
		sources:     make(map[string]bool),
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
	consumers, byFact, err := validateReaderHostConsumers(vocab, opts.HostConsumers)
	if err != nil {
		return nil, err
	}
	set.hostConsumers = consumers
	set.hostConsumersByFact = byFact
	return set, nil
}

// Vocabulary returns the effective ReaderFactVocabulary this binding set was validated against.
func (s *ReaderBindingSet) Vocabulary() ReaderFactVocabulary {
	if s == nil {
		return ReaderFactVocabulary{}
	}
	return s.vocab
}

// ScalarBindings returns a copy of the registered bindings for scalar name.
func (s *ReaderBindingSet) ScalarBindings(name string) []ReaderBindingRegistration {
	if s == nil {
		return nil
	}
	return slices.Clone(s.scalars[name])
}

// FamilyBindings returns a copy of the registered bindings for family pattern.
func (s *ReaderBindingSet) FamilyBindings(pattern string) []ReaderBindingRegistration {
	if s == nil {
		return nil
	}
	return slices.Clone(s.families[pattern])
}

func (s *ReaderBindingSet) validateRegistration(raw ReaderBindingRegistration) (ReaderBindingRegistration, error) {
	reg := raw
	reg.Name = strings.TrimSpace(reg.Name)
	if reg.Name == "" {
		return ReaderBindingRegistration{}, fmt.Errorf("reader binding assembly: empty binding name")
	}
	if strings.TrimSpace(reg.Source.Symbol) == "" {
		return ReaderBindingRegistration{}, fmt.Errorf("reader binding %s: source symbol is required", reg.Name)
	}
	if !validReaderSourceKinds[reg.Source.Kind] {
		return ReaderBindingRegistration{}, fmt.Errorf("reader binding %s: invalid source kind %q", reg.Name, reg.Source.Kind)
	}
	if !validReaderCapturePoints[reg.Capture] {
		return ReaderBindingRegistration{}, fmt.Errorf("reader binding %s: invalid capture point %q", reg.Name, reg.Capture)
	}
	if !validReaderAbsenceSemantics[reg.Absence] {
		return ReaderBindingRegistration{}, fmt.Errorf("reader binding %s: invalid absence semantics %q", reg.Name, reg.Absence)
	}
	if !reg.Authority.valid() {
		return ReaderBindingRegistration{}, fmt.Errorf("reader binding %s: invalid authority %s", reg.Name, reg.Authority)
	}
	roles, err := normalizeReaderRoles(reg.Name, reg.Applicability)
	if err != nil {
		return ReaderBindingRegistration{}, err
	}
	reg.Applicability.Roles = roles

	switch reg.Kind {
	case ReaderBindingScalar:
		spec, ok := s.vocab.Scalars[reg.Name]
		if !ok {
			return ReaderBindingRegistration{}, fmt.Errorf("reader binding %s: undeclared scalar fact", reg.Name)
		}
		if reg.Type != spec.Type {
			return ReaderBindingRegistration{}, fmt.Errorf("reader binding %s: type mismatch: binding has %q, catalog declares %q", reg.Name, reg.Type, spec.Type)
		}
	case ReaderBindingFamily:
		spec, ok := s.familyByPat[reg.Name]
		if !ok {
			return ReaderBindingRegistration{}, fmt.Errorf("reader binding %s: undeclared family pattern", reg.Name)
		}
		if reg.Type != spec.Type {
			return ReaderBindingRegistration{}, fmt.Errorf("reader binding %s: type mismatch: binding has %q, catalog declares %q", reg.Name, reg.Type, spec.Type)
		}
		if reg.Over != spec.Over {
			return ReaderBindingRegistration{}, fmt.Errorf("reader binding %s: domain mismatch: binding has %q, catalog declares %q", reg.Name, reg.Over, spec.Over)
		}
	default:
		return ReaderBindingRegistration{}, fmt.Errorf("reader binding %s: unknown binding kind %q", reg.Name, reg.Kind)
	}
	return reg, nil
}

func normalizeReaderRoles(name string, app ReaderApplicability) ([]string, error) {
	if app.AllRoles {
		if len(app.Roles) > 0 {
			return nil, fmt.Errorf("reader binding %s: cannot specify both AllRoles and explicit roles", name)
		}
		return nil, nil
	}
	if len(app.Roles) == 0 {
		return nil, fmt.Errorf("reader binding %s: applicability must specify roles or set AllRoles", name)
	}
	seen := make(map[string]bool, len(app.Roles))
	out := make([]string, 0, len(app.Roles))
	for _, raw := range app.Roles {
		role := strings.TrimSpace(raw)
		if !validReaderRoles[role] {
			return nil, fmt.Errorf("reader binding %s: invalid reader role %q", name, raw)
		}
		if !seen[role] {
			seen[role] = true
			out = append(out, role)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (s *ReaderBindingSet) addRegistration(reg ReaderBindingRegistration) error {
	target := s.scalars
	if reg.Kind == ReaderBindingFamily {
		target = s.families
	}
	for _, existing := range target[reg.Name] {
		if readerRolesOverlap(existing.Applicability, reg.Applicability) {
			return fmt.Errorf("reader binding %s: overlapping applicability between %s and %s", reg.Name, existing.Source.Symbol, reg.Source.Symbol)
		}
	}
	target[reg.Name] = append(target[reg.Name], reg)
	s.sources[reg.Source.Symbol] = true
	return nil
}

func readerRolesOverlap(a, b ReaderApplicability) bool {
	if a.AllRoles || b.AllRoles {
		return true
	}
	for _, r := range a.Roles {
		if slices.Contains(b.Roles, r) {
			return true
		}
	}
	return false
}

func (s *ReaderBindingSet) validateCompleteness(opts ReaderAssemblyOptions) error {
	if opts.RequireComplete {
		scalarNames := make([]string, 0, len(s.vocab.Scalars))
		for name := range s.vocab.Scalars {
			scalarNames = append(scalarNames, name)
		}
		sort.Strings(scalarNames)
		for _, name := range scalarNames {
			if err := checkReaderRolesCovered(ReaderBindingScalar, name, s.scalars[name]); err != nil {
				return err
			}
		}
		for _, fam := range s.vocab.Families {
			if err := checkReaderRolesCovered(ReaderBindingFamily, fam.Pattern, s.families[fam.Pattern]); err != nil {
				return err
			}
		}
		return nil
	}
	for _, name := range opts.RequiredScalars {
		if _, ok := s.vocab.Scalars[name]; !ok {
			return fmt.Errorf("reader binding assembly: required scalar %q is not declared in catalog", name)
		}
		if err := checkReaderRolesCovered(ReaderBindingScalar, name, s.scalars[name]); err != nil {
			return err
		}
	}
	for _, pat := range opts.RequiredFamilies {
		if _, ok := s.familyByPat[pat]; !ok {
			return fmt.Errorf("reader binding assembly: required family %q is not declared in catalog", pat)
		}
		if err := checkReaderRolesCovered(ReaderBindingFamily, pat, s.families[pat]); err != nil {
			return err
		}
	}
	return nil
}

func checkReaderRolesCovered(kind ReaderBindingKind, name string, regs []ReaderBindingRegistration) error {
	if len(regs) == 0 {
		return fmt.Errorf("reader binding assembly: missing binding for declared %s %q", kind, name)
	}
	covered := map[string]bool{}
	for _, reg := range regs {
		if reg.Applicability.AllRoles {
			return nil
		}
		for _, role := range reg.Applicability.Roles {
			covered[role] = true
		}
	}
	for _, role := range []string{ReaderRoleCoordinator, ReaderRoleWorker} {
		if !covered[role] {
			return fmt.Errorf("reader binding assembly: %s %q has uncovered role %q", kind, name, role)
		}
	}
	return nil
}

// ReaderPublisher enforces typed Reader scalar and family writes for one request role.
type ReaderPublisher struct {
	set           *ReaderBindingSet
	role          string
	offeredTools  map[string]bool
	scalars       map[string]any
	scalarPresent map[string]bool
	scalarAuth    map[string]ReaderFactAuthority
	scalarSource  map[string]string
	families      map[string]map[string]any
	familyAuth    map[string]map[string]ReaderFactAuthority
	familySource  map[string]map[string]string
}

func (p *ReaderPublisher) allowOfferedTools(offered map[string]bool) {
	if p == nil || len(offered) == 0 {
		return
	}
	if p.offeredTools == nil {
		p.offeredTools = make(map[string]bool, len(offered))
	}
	for name, ok := range offered {
		if ok && toolschema.ValidToolName(name) {
			p.offeredTools[name] = true
		}
	}
}

// NewPublisher creates a request-scoped publisher for role (coordinator or worker).
func (s *ReaderBindingSet) NewPublisher(role string) (*ReaderPublisher, error) {
	if s == nil {
		return nil, fmt.Errorf("reader publisher: nil binding set")
	}
	role = strings.TrimSpace(role)
	if !validReaderRoles[role] {
		return nil, fmt.Errorf("reader publisher: invalid role %q", role)
	}
	return &ReaderPublisher{
		set:           s,
		role:          role,
		scalars:       make(map[string]any),
		scalarPresent: make(map[string]bool),
		scalarAuth:    make(map[string]ReaderFactAuthority),
		scalarSource:  make(map[string]string),
		families:      make(map[string]map[string]any),
		familyAuth:    make(map[string]map[string]ReaderFactAuthority),
		familySource:  make(map[string]map[string]string),
	}, nil
}

// ReaderSourcePublisher is a narrow publication capability bound to one declared
// Reader source symbol. It may publish only scalars and families whose selected binding
// declares that exact source symbol, using the binding's declared authority.
type ReaderSourcePublisher struct {
	pub          *ReaderPublisher
	sourceSymbol string
}

// ForSource returns a narrow publication capability bound to sourceSymbol.
func (p *ReaderPublisher) ForSource(sourceSymbol string) (*ReaderSourcePublisher, error) {
	if p == nil || p.set == nil {
		return nil, fmt.Errorf("reader publisher: uninitialized publisher")
	}
	sourceSymbol = strings.TrimSpace(sourceSymbol)
	if sourceSymbol == "" {
		return nil, fmt.Errorf("reader publisher: source symbol is required")
	}
	if !p.set.sources[sourceSymbol] {
		return nil, fmt.Errorf("reader publisher: unregistered source symbol %q", sourceSymbol)
	}
	return &ReaderSourcePublisher{pub: p, sourceSymbol: sourceSymbol}, nil
}

// PublishReaderScalar writes a typed scalar observation through a source-scoped publisher.
func PublishReaderScalar[T any](sp *ReaderSourcePublisher, key ReaderScalarKey[T], value T) error {
	if sp == nil || sp.pub == nil {
		return fmt.Errorf("reader publisher: nil source publisher for %s", key.Name)
	}
	return sp.pub.publishScalarValue(key.Name, value, sp.sourceSymbol)
}

// PublishReaderFamilyMember writes a typed family member through a source-scoped publisher,
// checking family declaration, source identity, role applicability, and effective-catalog domain membership.
func PublishReaderFamilyMember[T any](sp *ReaderSourcePublisher, family ReaderFamilyKey[T], member string, value T) error {
	if sp == nil || sp.pub == nil {
		return fmt.Errorf("reader publisher: nil source publisher for %s", family.Pattern)
	}
	return sp.pub.publishFamilyMemberValue(family.Pattern, member, value, sp.sourceSymbol)
}

func (p *ReaderPublisher) publishScalarValue(name string, value any, sourceSymbol string) error {
	reg, err := p.selectScalar(name)
	if err != nil {
		return err
	}
	if reg.Source.Symbol != sourceSymbol {
		return fmt.Errorf("reader binding %s: source %q cannot publish fact bound to %q", name, sourceSymbol, reg.Source.Symbol)
	}
	if !matchesReaderType(reg.Type, value) {
		return fmt.Errorf("reader binding %s: value of type %T does not match declared type %s", name, value, reg.Type)
	}
	if prevAuth, existed := p.scalarAuth[name]; existed {
		if reg.Authority < prevAuth {
			return nil
		}
		if reg.Authority == prevAuth && p.scalarSource[name] != reg.Source.Symbol {
			return fmt.Errorf("reader binding %s: conflicting %s writes from %s and %s", name, reg.Authority, p.scalarSource[name], reg.Source.Symbol)
		}
	}
	p.scalars[name] = cloneReaderValue(value)
	p.scalarPresent[name] = true
	p.scalarAuth[name] = reg.Authority
	p.scalarSource[name] = reg.Source.Symbol
	return nil
}

func (p *ReaderPublisher) publishFamilyMemberValue(pattern, member string, value any, sourceSymbol string) error {
	reg, err := p.selectFamily(pattern)
	if err != nil {
		return err
	}
	if reg.Source.Symbol != sourceSymbol {
		return fmt.Errorf("reader family %s: source %q cannot publish family bound to %q", pattern, sourceSymbol, reg.Source.Symbol)
	}
	spec := p.set.familyByPat[pattern]
	member = strings.TrimSpace(member)
	if member == "" {
		return fmt.Errorf("reader family %s: empty member name", pattern)
	}
	if !p.memberInDomain(spec, member) {
		return fmt.Errorf("reader family %s: member %q is outside effective %s domain", pattern, member, spec.Over)
	}
	if !matchesReaderType(reg.Type, value) {
		return fmt.Errorf("reader family %s.%s: value of type %T does not match declared type %s", pattern, member, value, reg.Type)
	}
	if p.families[pattern] == nil {
		p.families[pattern] = make(map[string]any)
		p.familyAuth[pattern] = make(map[string]ReaderFactAuthority)
		p.familySource[pattern] = make(map[string]string)
	}
	if prevAuth, existed := p.familyAuth[pattern][member]; existed {
		if reg.Authority < prevAuth {
			return nil
		}
		if reg.Authority == prevAuth && p.familySource[pattern][member] != reg.Source.Symbol {
			return fmt.Errorf("reader family %s.%s: conflicting %s writes from %s and %s",
				pattern, member, reg.Authority, p.familySource[pattern][member], reg.Source.Symbol)
		}
	}
	p.families[pattern][member] = cloneReaderValue(value)
	p.familyAuth[pattern][member] = reg.Authority
	p.familySource[pattern][member] = reg.Source.Symbol
	return nil
}

func (p *ReaderPublisher) selectScalar(name string) (ReaderBindingRegistration, error) {
	regs := p.set.scalars[name]
	if len(regs) == 0 {
		return ReaderBindingRegistration{}, fmt.Errorf("reader binding %s: no registered binding", name)
	}
	for _, reg := range regs {
		if reg.Applicability.AllRoles || slices.Contains(reg.Applicability.Roles, p.role) {
			return reg, nil
		}
	}
	return ReaderBindingRegistration{}, fmt.Errorf("reader binding %s: not applicable to role %q", name, p.role)
}

func (p *ReaderPublisher) selectFamily(pattern string) (ReaderBindingRegistration, error) {
	regs := p.set.families[pattern]
	if len(regs) == 0 {
		return ReaderBindingRegistration{}, fmt.Errorf("reader family %s: no registered binding", pattern)
	}
	for _, reg := range regs {
		if reg.Applicability.AllRoles || slices.Contains(reg.Applicability.Roles, p.role) {
			return reg, nil
		}
	}
	return ReaderBindingRegistration{}, fmt.Errorf("reader family %s: not applicable to role %q", pattern, p.role)
}

func (p *ReaderPublisher) memberInDomain(spec ReaderFactFamilySpec, member string) bool {
	if p.set.memberInDomain(spec, member) {
		return true
	}
	return spec.Pattern == ReaderFamilyProfileHas.Pattern && p.offeredTools[member]
}

func (s *ReaderBindingSet) memberInDomain(spec ReaderFactFamilySpec, member string) bool {
	switch spec.Over {
	case "tools":
		if spec.Prefix == "receipt_kind" {
			return s.vocab.ReceiptTools[member]
		}
		return s.vocab.Tools[member]
	case "evidence_kinds":
		return s.vocab.EvidenceKinds[member]
	case "skills":
		return s.vocab.Skills[member]
	case "command_programs":
		return toolcontract.IsDeclaredCommandProgram(member)
	default:
		return false
	}
}

// ApplyTo projects all published scalar and family facts onto out.
func (p *ReaderPublisher) ApplyTo(out map[string]any) {
	if p == nil || out == nil {
		return
	}
	for name, val := range p.scalars {
		if root, sub, hasDot := strings.Cut(name, "."); hasDot && !strings.Contains(sub, ".") {
			existing, _ := out[root].(map[string]any)
			nested := make(map[string]any, len(existing)+1)
			maps.Copy(nested, existing)
			nested[sub] = cloneReaderValue(val)
			out[root] = nested
			continue
		}
		out[name] = cloneReaderValue(val)
	}
	for pat, members := range p.families {
		spec := p.set.familyByPat[pat]
		if spec.Nested {
			out[spec.Prefix] = projectNestedFamilyMap(spec.Type, members)
			continue
		}
		for k, v := range members {
			out[spec.Prefix+k] = cloneReaderValue(v)
		}
	}
}

func projectNestedFamilyMap(typ string, members map[string]any) any {
	switch typ {
	case "bool":
		nested := make(map[string]bool, len(members))
		for k, v := range members {
			nested[k], _ = v.(bool)
		}
		return nested
	case "string":
		nested := make(map[string]string, len(members))
		for k, v := range members {
			nested[k], _ = v.(string)
		}
		return nested
	default:
		nested := make(map[string]any, len(members))
		for k, v := range members {
			nested[k] = cloneReaderValue(v)
		}
		return nested
	}
}

// Project returns a new map containing all published scalar and family facts.
func (p *ReaderPublisher) Project() map[string]any {
	out := make(map[string]any, len(p.scalars))
	p.ApplyTo(out)
	return out
}

func matchesReaderType(typ string, value any) bool {
	switch typ {
	case "bool":
		_, ok := value.(bool)
		return ok
	case "int":
		_, ok := value.(int)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "[]string":
		_, ok := value.([]string)
		return ok
	case "[]map[string]any":
		_, ok := value.([]map[string]any)
		return ok
	default:
		return false
	}
}

func cloneReaderValue(value any) any {
	switch v := value.(type) {
	case []string:
		if v == nil {
			return []string(nil)
		}
		out := make([]string, len(v))
		copy(out, v)
		return out
	case []map[string]any:
		if v == nil {
			return []map[string]any(nil)
		}
		out := make([]map[string]any, len(v))
		for i, item := range v {
			out[i] = maps.Clone(item)
		}
		return out
	default:
		return value
	}
}
