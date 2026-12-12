package oar

import (
	"fmt"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcore"
)

// FactSourceKind classifies the underlying host observation that supplies a fact.
type FactSourceKind string

const (
	SourceCatalogProperty FactSourceKind = "catalog_property"
	SourceTypedEvent      FactSourceKind = "typed_event"
	SourceLedgerRecord    FactSourceKind = "ledger_record"
	SourcePureDerivation  FactSourceKind = "pure_derivation"
	SourceEngineCounter   FactSourceKind = "engine_counter"
	SourceDetector        FactSourceKind = "detector"
	SourceReviewDetail    FactSourceKind = "review_detail"
	SourceDiagnostic      FactSourceKind = "diagnostic"
)

var validFactSourceKinds = map[FactSourceKind]bool{
	SourceCatalogProperty: true,
	SourceTypedEvent:      true,
	SourceLedgerRecord:    true,
	SourcePureDerivation:  true,
	SourceEngineCounter:   true,
	SourceDetector:        true,
	SourceReviewDetail:    true,
	SourceDiagnostic:      true,
}

// FactSource identifies the compiled Go symbol and semantic kind that produces a fact.
type FactSource struct {
	Symbol      string
	Kind        FactSourceKind
	Description string
}

// CapturePoint identifies when in the lifecycle an observation is captured.
type CapturePoint string

const (
	CaptureOccurrence    CapturePoint = "occurrence"
	CaptureLazy          CapturePoint = "lazy"
	CaptureDetector      CapturePoint = "detector"
	CaptureEngineCounter CapturePoint = "engine_counter"
	CaptureFunction      CapturePoint = "function"
)

var validCapturePoints = map[CapturePoint]bool{
	CaptureOccurrence:    true,
	CaptureLazy:          true,
	CaptureDetector:      true,
	CaptureEngineCounter: true,
	CaptureFunction:      true,
}

// AbsenceSemantics specifies how an absent observation behaves internally and outwardly.
type AbsenceSemantics string

const (
	// AbsenceZeroDefault presents absence as the spec-defined typed zero.
	AbsenceZeroDefault AbsenceSemantics = "zero_default"
	// AbsenceExplicitZeroDistinct tracks internal presence so absent and explicit zero differ
	// while preserving the spec-defined outward zero representation.
	AbsenceExplicitZeroDistinct AbsenceSemantics = "explicit_zero_distinct"
	// AbsenceRequired rejects evaluation when the observation is omitted in an applicable context.
	AbsenceRequired AbsenceSemantics = "required"
)

var validAbsenceSemantics = map[AbsenceSemantics]bool{
	AbsenceZeroDefault:          true,
	AbsenceExplicitZeroDistinct: true,
	AbsenceRequired:             true,
}

// FactAuthority ranks write precedence when multiple contributors touch a fact.
type FactAuthority int

const (
	AuthorityDiagnostic    FactAuthority = 1
	AuthorityAuthoritative FactAuthority = 2
	AuthorityEngine        FactAuthority = 3
)

func (a FactAuthority) valid() bool {
	return a == AuthorityDiagnostic || a == AuthorityAuthoritative || a == AuthorityEngine
}

// String returns the stable textual name of a FactAuthority.
func (a FactAuthority) String() string {
	switch a {
	case AuthorityDiagnostic:
		return "diagnostic"
	case AuthorityAuthoritative:
		return "authoritative"
	case AuthorityEngine:
		return "engine"
	default:
		return fmt.Sprintf("unknown(%d)", int(a))
	}
}

// Session role vocabulary for conditional fact applicability.
const (
	SessionRoleCoordinator = "coordinator"
	SessionRoleWorker      = "worker"
)

var validSessionRoles = map[string]bool{
	SessionRoleCoordinator: true,
	SessionRoleWorker:      true,
}

// FactApplicability declares the contexts in which a binding applies.
// Either AllApplicableAnchors is true or Anchors names explicit declared anchors.
// EventKinds and SessionRoles narrow applicability; empty means all values in that dimension.
type FactApplicability struct {
	AllApplicableAnchors bool
	Anchors              []string
	EventKinds           []string
	SessionRoles         []string
}

// EvaluationContext identifies the concrete occurrence context at publication time.
type EvaluationContext struct {
	Anchor      string
	EventKind   string
	SessionRole string
}

// FactKey is a typed identifier for one declared scalar OAR fact.
type FactKey[T any] struct {
	Name string
	Type oarcore.FactType
}

// NewFactKey constructs a typed scalar fact key, validating T against typ.
func NewFactKey[T any](name string, typ oarcore.FactType) FactKey[T] {
	var zero T
	if !matchesGoType(typ, zero) {
		panic(fmt.Sprintf("oar: fact key %q Go type %T does not match declared OAR type %s", name, zero, typ))
	}
	return FactKey[T]{Name: name, Type: typ}
}

// Read extracts a typed value from an activation map.
func (k FactKey[T]) Read(activation map[string]any) (T, bool) {
	var zero T
	if activation == nil {
		return zero, false
	}
	raw, ok := activation[k.Name]
	if !ok {
		return zero, false
	}
	v, ok := raw.(T)
	if !ok {
		return zero, false
	}
	return v, true
}

// FunctionKey is a typed identifier for one declared OAR observation function.
type FunctionKey[Arg, Ret any] struct {
	Name string
	Sig  oarcore.FunctionSig
}

// NewFunctionKey constructs a typed observation function key, validating Arg and Ret against sig.
func NewFunctionKey[Arg, Ret any](name string, sig oarcore.FunctionSig) FunctionKey[Arg, Ret] {
	var zeroArg Arg
	var zeroRet Ret
	if !matchesGoType(sig.Arg, zeroArg) {
		panic(fmt.Sprintf("oar: function key %q arg Go type %T does not match OAR type %s", name, zeroArg, sig.Arg))
	}
	if !matchesGoType(sig.Ret, zeroRet) {
		panic(fmt.Sprintf("oar: function key %q ret Go type %T does not match OAR type %s", name, zeroRet, sig.Ret))
	}
	return FunctionKey[Arg, Ret]{Name: name, Sig: sig}
}

// BindingKind distinguishes scalar fact bindings from observation function bindings.
type BindingKind string

const (
	BindingKindFact     BindingKind = "fact"
	BindingKindFunction BindingKind = "function"
)

// BindingRegistration is one typed host-fact or observation-function binding submitted to assembly.
type BindingRegistration struct {
	Kind          BindingKind
	Name          string
	FactType      oarcore.FactType
	FunctionSig   oarcore.FunctionSig
	Source        FactSource
	Applicability FactApplicability
	Capture       CapturePoint
	Absence       AbsenceSemantics
	Authority     FactAuthority
	// Function is the executable handler when Kind == BindingKindFunction.
	Function func(arg any) (any, error)
}

// ScalarBinding constructs a BindingRegistration from a typed FactKey.
func ScalarBinding[T any](
	key FactKey[T],
	source FactSource,
	applicability FactApplicability,
	capture CapturePoint,
	absence AbsenceSemantics,
	authority FactAuthority,
) BindingRegistration {
	return BindingRegistration{
		Kind:          BindingKindFact,
		Name:          key.Name,
		FactType:      key.Type,
		Source:        source,
		Applicability: applicability,
		Capture:       capture,
		Absence:       absence,
		Authority:     authority,
	}
}

// CallableBinding constructs a BindingRegistration from a typed FunctionKey and typed handler.
func CallableBinding[Arg, Ret any](
	key FunctionKey[Arg, Ret],
	source FactSource,
	applicability FactApplicability,
	absence AbsenceSemantics,
	authority FactAuthority,
	fn func(Arg) (Ret, error),
) BindingRegistration {
	var wrapped func(any) (any, error)
	if fn != nil {
		wrapped = func(raw any) (any, error) {
			arg, ok := raw.(Arg)
			if !ok {
				var zero Arg
				return nil, fmt.Errorf("oar function %s: argument has type %T, want %T", key.Name, raw, zero)
			}
			return fn(arg)
		}
	}
	return BindingRegistration{
		Kind:          BindingKindFunction,
		Name:          key.Name,
		FunctionSig:   key.Sig,
		Source:        source,
		Applicability: applicability,
		Capture:       CaptureFunction,
		Absence:       absence,
		Authority:     authority,
		Function:      wrapped,
	}
}

// FactPublisher enforces declared bindings, context applicability, types, and authority
// when publishing host observations for one occurrence.
type FactPublisher struct {
	set        *BindingSet
	evalCtx    EvaluationContext
	values     map[string]any
	present    map[string]bool
	authority  map[string]FactAuthority
	writtenBy  map[string]string
}

// NewPublisher creates a scoped publisher for one anchor occurrence.
func (s *BindingSet) NewPublisher(evalCtx EvaluationContext) (*FactPublisher, error) {
	if s == nil {
		return nil, fmt.Errorf("oar binding publisher: nil binding set")
	}
	anchor := s.normalizeAnchor(evalCtx.Anchor)
	if anchor == "" {
		return nil, fmt.Errorf("oar binding publisher: anchor is required")
	}
	if !s.declaresAnchor(anchor) {
		return nil, fmt.Errorf("oar binding publisher: undeclared anchor %q", evalCtx.Anchor)
	}
	role := strings.TrimSpace(evalCtx.SessionRole)
	if role != "" && !validSessionRoles[role] {
		return nil, fmt.Errorf("oar binding publisher: unknown session role %q", evalCtx.SessionRole)
	}
	return &FactPublisher{
		set: s,
		evalCtx: EvaluationContext{
			Anchor:      anchor,
			EventKind:   strings.TrimSpace(evalCtx.EventKind),
			SessionRole: role,
		},
		values:    make(map[string]any),
		present:   make(map[string]bool),
		authority: make(map[string]FactAuthority),
		writtenBy: make(map[string]string),
	}, nil
}

// PublishFact writes a typed scalar observation through a validated FactPublisher.
func PublishFact[T any](pub *FactPublisher, key FactKey[T], value T) error {
	if pub == nil {
		return fmt.Errorf("oar binding publisher: nil publisher for %s", key.Name)
	}
	return pub.PublishValue(key.Name, value)
}

// PublishValue validates and records a fact value against the binding selected for this context.
func (p *FactPublisher) PublishValue(name string, value any) error {
	if p == nil || p.set == nil {
		return fmt.Errorf("oar binding publisher: uninitialized publisher")
	}
	reg, err := p.set.selectFactBinding(name, p.evalCtx)
	if err != nil {
		return err
	}
	normalized, ok := normalizeFactValue(reg.FactType, value)
	if !ok {
		return fmt.Errorf("oar binding %s: value of type %T does not match declared type %s", name, value, reg.FactType)
	}
	return p.recordWrite(name, normalized, reg.Authority, reg.Source.Symbol)
}

// PublishWithAuthority validates a write with an explicit contributor authority, enforcing
// precedence rules (for example, diagnostic metadata cannot override an authoritative source).
func (p *FactPublisher) PublishWithAuthority(name string, value any, authority FactAuthority, sourceSymbol string) error {
	if p == nil || p.set == nil {
		return fmt.Errorf("oar binding publisher: uninitialized publisher")
	}
	if !authority.valid() {
		return fmt.Errorf("oar binding %s: invalid authority %s", name, authority)
	}
	reg, err := p.set.selectFactBinding(name, p.evalCtx)
	if err != nil {
		return err
	}
	if authority > reg.Authority {
		return fmt.Errorf("oar binding %s: contributor authority %s exceeds declared binding authority %s", name, authority, reg.Authority)
	}
	normalized, ok := normalizeFactValue(reg.FactType, value)
	if !ok {
		return fmt.Errorf("oar binding %s: value of type %T does not match declared type %s", name, value, reg.FactType)
	}
	if strings.TrimSpace(sourceSymbol) == "" {
		sourceSymbol = reg.Source.Symbol
	}
	return p.recordWrite(name, normalized, authority, sourceSymbol)
}

func (p *FactPublisher) recordWrite(name string, value any, authority FactAuthority, sourceSymbol string) error {
	if prevAuth, existed := p.authority[name]; existed {
		if authority < prevAuth {
			return nil
		}
		if authority == prevAuth && p.writtenBy[name] != sourceSymbol {
			return fmt.Errorf("oar binding %s: conflicting %s writes from %s and %s", name, authority, p.writtenBy[name], sourceSymbol)
		}
	}
	p.values[name] = value
	p.present[name] = true
	p.authority[name] = authority
	p.writtenBy[name] = sourceSymbol
	return nil
}

// Present reports whether name was explicitly published in this occurrence,
// distinguishing explicit zero from absence.
func (p *FactPublisher) Present(name string) bool {
	return p != nil && p.present[name]
}

// AuthorityOf reports the winning authority for name, or 0 if unpublished.
func (p *FactPublisher) AuthorityOf(name string) FactAuthority {
	if p == nil {
		return 0
	}
	return p.authority[name]
}

// ValidateRequired checks that every required binding applicable to this context was published.
func (p *FactPublisher) ValidateRequired() error {
	if p == nil || p.set == nil {
		return nil
	}
	for _, name := range p.set.sortedFactNames() {
		reg, err := p.set.selectFactBinding(name, p.evalCtx)
		if err != nil {
			continue
		}
		if reg.Absence == AbsenceRequired && !p.present[name] {
			return fmt.Errorf("oar binding %s: required fact absent at anchor %s", name, p.evalCtx.Anchor)
		}
	}
	return nil
}

// Project returns a flat activation map copy of all published facts.
func (p *FactPublisher) Project() map[string]any {
	if p == nil {
		return map[string]any{}
	}
	return maps.Clone(p.values)
}

// ProjectWithDefaults returns a flat activation map containing published facts plus
// spec-defined zero defaults for applicable zero-default bindings not yet published.
func (p *FactPublisher) ProjectWithDefaults() (map[string]any, error) {
	if err := p.ValidateRequired(); err != nil {
		return nil, err
	}
	out := maps.Clone(p.values)
	for _, name := range p.set.sortedFactNames() {
		if p.present[name] {
			continue
		}
		reg, err := p.set.selectFactBinding(name, p.evalCtx)
		if err != nil {
			continue
		}
		out[name] = zeroValueForOARType(reg.FactType)
	}
	return out, nil
}

func matchesGoType(typ oarcore.FactType, sample any) bool {
	switch typ {
	case oarcore.TypeBool:
		_, ok := sample.(bool)
		return ok
	case oarcore.TypeInt:
		switch sample.(type) {
		case int, int64:
			return true
		}
		return false
	case oarcore.TypeDouble:
		_, ok := sample.(float64)
		return ok
	case oarcore.TypeString:
		_, ok := sample.(string)
		return ok
	case oarcore.TypeListString:
		_, ok := sample.([]string)
		return ok
	case oarcore.TypeMap:
		_, ok := sample.(map[string]any)
		return ok
	case oarcore.TypeListMap:
		_, ok := sample.([]map[string]any)
		return ok
	default:
		return false
	}
}

func normalizeFactValue(typ oarcore.FactType, value any) (any, bool) {
	switch typ {
	case oarcore.TypeBool:
		v, ok := value.(bool)
		return v, ok
	case oarcore.TypeInt:
		switch v := value.(type) {
		case int:
			return int64(v), true
		case int64:
			return v, true
		default:
			return nil, false
		}
	case oarcore.TypeDouble:
		v, ok := value.(float64)
		return v, ok
	case oarcore.TypeString:
		v, ok := value.(string)
		return v, ok
	case oarcore.TypeListString:
		if value == nil {
			return []string{}, true
		}
		v, ok := value.([]string)
		if !ok {
			return nil, false
		}
		if v == nil {
			return []string{}, true
		}
		return append([]string(nil), v...), true
	case oarcore.TypeMap:
		if value == nil {
			return map[string]any{}, true
		}
		v, ok := value.(map[string]any)
		if !ok {
			return nil, false
		}
		return maps.Clone(v), true
	case oarcore.TypeListMap:
		if value == nil {
			return []map[string]any{}, true
		}
		v, ok := value.([]map[string]any)
		if !ok {
			return nil, false
		}
		out := make([]map[string]any, len(v))
		for i, item := range v {
			out[i] = maps.Clone(item)
		}
		return out, true
	default:
		return nil, false
	}
}

func zeroValueForOARType(typ oarcore.FactType) any {
	switch typ {
	case oarcore.TypeBool:
		return false
	case oarcore.TypeInt:
		return int64(0)
	case oarcore.TypeDouble:
		return float64(0)
	case oarcore.TypeString:
		return ""
	case oarcore.TypeListString:
		return []string{}
	case oarcore.TypeMap:
		return map[string]any{}
	case oarcore.TypeListMap:
		return []map[string]any{}
	default:
		return nil
	}
}
