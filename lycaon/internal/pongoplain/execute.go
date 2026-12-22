package pongoplain

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/flosch/pongo2/v6"

	"github.com/lycaon/lycaon/internal/hostsyntax"
)

// execStateKey carries the per-render executionState in pongo2.Context. It
// satisfies pongo2's identifier check while lexing as TokenNumber in templates,
// so template expressions and bindings cannot reference or shadow it.
const execStateKey = "0"

type executionAbort struct{ err error }

type executionState struct {
	ctx          context.Context
	steps        int
	forDepth     int
	includeDepth int
	includes     int
	onStep       func(step int)
	// includePath lists the include tags enclosing the current node, kept
	// only while a recorder observes conditions.
	includePath []string
	// unobserved marks a render no reader receives; it records nothing.
	unobserved     bool
	scopedRecorder *BranchRecorder
	// provActive marks the provenance observer pass; emitted records sealed
	// hostsyntax.Encoded values with exact byte spans [Start, End) in obsBuf,
	// and dynamicSpans records every dynamic output byte span in obsBuf.
	provActive   bool
	plainPublic  pongo2.Context
	obsBuf       *bytes.Buffer
	emitted      []EmittedValue
	dynamicSpans []ByteSpan
}

// ObservingOutput reports whether a render on ctx has an active output observer.
func ObservingOutput(ctx context.Context) bool {
	rec := ActiveBranchRecorder.Load()
	if rec != nil && rec.SelectRecorder != nil && ctx != nil {
		if scoped := rec.SelectRecorder(ctx); scoped != nil {
			rec = scoped
		}
	}
	return rec != nil && rec.ObserveOutput != nil
}

// recorder is the active branch recorder for a render that a reader receives,
// or nil.
func (s *executionState) recorder() *BranchRecorder {
	if s.unobserved {
		return nil
	}
	if s.scopedRecorder != nil {
		return s.scopedRecorder
	}
	return ActiveBranchRecorder.Load()
}

func (s *executionState) checkContext() {
	if err := s.ctx.Err(); err != nil {
		panic(executionAbort{err: fmt.Errorf("%w: %w", ErrExecutionLimit, err)})
	}
}

func (s *executionState) step() {
	s.checkContext()
	s.steps++
	if s.steps > MaxExecutionSteps {
		panic(executionAbort{err: fmt.Errorf("%w: more than %d execution steps", ErrExecutionLimit, MaxExecutionSteps)})
	}
	if s.onStep != nil {
		s.onStep(s.steps)
		s.checkContext()
	}
}

// requireExecState refuses a tracked tag rendered outside Execute.
func requireExecState(ctx *pongo2.ExecutionContext) (*executionState, *pongo2.Error) {
	if state, ok := ctx.Public[execStateKey].(*executionState); ok {
		return state, nil
	}
	return nil, ctx.OrigError(fmt.Errorf("%w: missing execution state", ErrExecutionLimit), nil)
}

type boundedWriter struct {
	state *executionState
	buf   bytes.Buffer
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	w.state.checkContext()
	w.state.step()
	if len(p) > MaxOutputBytes-w.buf.Len() {
		panic(executionAbort{err: fmt.Errorf("%w: more than %d bytes", ErrOutputLimit, MaxOutputBytes)})
	}
	return w.buf.Write(p)
}

func wrapPongoError(prefix string, err error) error {
	var pErr *pongo2.Error
	if errors.As(err, &pErr) && pErr.OrigError != nil {
		return fmt.Errorf("%s: %s: %w", prefix, pErr.Error(), pErr.OrigError)
	}
	return fmt.Errorf("%s: %w", prefix, err)
}

// Execute renders with a bounded data-only context and deterministic step budget.
func Execute(ctx context.Context, tpl *pongo2.Template, values map[string]any) (string, error) {
	return executeWithHook(ctx, tpl, values, nil, false)
}

func executeWithHook(
	ctx context.Context,
	tpl *pongo2.Template,
	values map[string]any,
	onStep func(step int),
	unobserved bool,
) (out string, err error) {
	if tpl == nil {
		return "", fmt.Errorf("pongoplain: execute nil template")
	}
	if ctx == nil {
		return "", fmt.Errorf("pongoplain: execute context required")
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", fmt.Errorf("%w: %w", ErrExecutionLimit, ctxErr)
	}
	state := &executionState{ctx: ctx, onStep: onStep, unobserved: unobserved}
	rec := state.recorder()
	if rec != nil && rec.SelectRecorder != nil {
		if scoped := rec.SelectRecorder(ctx); scoped != nil {
			state.scopedRecorder, rec = scoped, scoped
		}
	}
	collectProv := rec != nil && rec.ObserveOutput != nil
	normalized, provMap, _, normErr := normalizeContext(values, collectProv)
	if normErr != nil {
		return "", normErr
	}
	normalized[execStateKey] = state
	if rec != nil {
		if name, ok := templateName(tpl); ok {
			rec.recordRender(name)
		}
	}

	out, err = executeReal(tpl, state, normalized)
	if err != nil {
		return "", err
	}
	if rec != nil && rec.ObserveOutput != nil {
		name, _ := templateName(tpl)
		obs := runProvenanceObserver(ctx, tpl, normalized, provMap, out)
		rec.ObserveOutput(name, out, obs)
	}
	return out, nil
}

// executeReal runs the actual template render inside its own panic-recovery
// boundary so observer failures or panics can never perturb real output.
func executeReal(tpl *pongo2.Template, state *executionState, normalized map[string]any) (out string, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			out = ""
			if abort, ok := recovered.(executionAbort); ok {
				err = abort.err
			} else {
				err = errors.New("pongoplain: internal execution panic")
			}
		}
	}()
	writer := &boundedWriter{state: state}
	if execErr := tpl.ExecuteWriterUnbuffered(pongo2.Context(normalized), writer); execErr != nil {
		return "", wrapPongoError("pongoplain: execute", execErr)
	}
	return writer.buf.String(), nil
}

// runProvenanceObserver executes the provenance observer template inside an
// isolated recovery boundary and verifies byte-for-byte parity with out.
func runProvenanceObserver(
	ctx context.Context,
	tpl *pongo2.Template,
	normalized map[string]any,
	provMap map[string]any,
	out string,
) (obs OutputObservation) {
	defer func() {
		if recovered := recover(); recovered != nil {
			obs = OutputObservation{
				Observed:   false,
				ObserveErr: fmt.Sprintf("observer panic: %v", recovered),
			}
		}
	}()
	obsTpl, obsErr := observerTemplateFor(tpl)
	if obsErr != nil {
		return OutputObservation{Observed: false, ObserveErr: fmt.Sprintf("observer template: %v", obsErr)}
	}
	if obsTpl == nil {
		return OutputObservation{Observed: false, ObserveErr: "observer template unavailable"}
	}
	obsState := &executionState{
		ctx:         ctx,
		unobserved:  true,
		provActive:  true,
		plainPublic: pongo2.Context(normalized),
	}
	normalized[execStateKey] = obsState
	obsCtx := make(pongo2.Context, len(provMap)+1)
	for k, v := range provMap {
		obsCtx[k] = v
	}
	obsCtx[execStateKey] = obsState
	obsWriter := &boundedWriter{state: obsState}
	obsState.obsBuf = &obsWriter.buf
	if obsExecErr := obsTpl.ExecuteWriterUnbuffered(obsCtx, obsWriter); obsExecErr != nil {
		return OutputObservation{Observed: false, ObserveErr: fmt.Sprintf("observer execute: %v", obsExecErr)}
	}
	if obsWriter.buf.String() != out {
		return OutputObservation{Observed: false, ObserveErr: "observer output diverged from rendered output"}
	}
	return OutputObservation{
		Emitted:      obsState.emitted,
		DynamicSpans: obsState.dynamicSpans,
		Observed:     true,
	}
}

// ExecuteDetached renders under deterministic resource and execution bounds.
func ExecuteDetached(tpl *pongo2.Template, values map[string]any) (string, error) {
	return Execute(context.Background(), tpl, values)
}

// ExecuteDetachedUnobserved renders exactly as ExecuteDetached for a decision
// no reader receives, such as an admission probe; branch and condition
// recording skip it.
func ExecuteDetachedUnobserved(tpl *pongo2.Template, values map[string]any) (string, error) {
	return executeWithHook(context.Background(), tpl, values, nil, true)
}

type contextBudget struct {
	nodes       int
	bytes       int
	seen        map[visit]bool
	collectProv bool
	hasProv     bool
}

type visit struct {
	typ reflect.Type
	ptr uintptr
}

func normalizeContext(values map[string]any, collectProv bool) (map[string]any, map[string]any, bool, error) {
	if values == nil {
		return map[string]any{}, nil, false, nil
	}
	b := &contextBudget{seen: make(map[visit]bool), collectProv: collectProv}
	v, prov, err := b.normalize(reflect.ValueOf(values), 0)
	if err != nil {
		return nil, nil, false, err
	}
	var provMap map[string]any
	if pm, ok := prov.(map[string]any); ok {
		provMap = pm
	}
	return v.Interface().(map[string]any), provMap, b.hasProv, nil
}

func (b *contextBudget) normalize(v reflect.Value, depth int) (reflect.Value, any, error) {
	if depth > MaxContextDepth {
		return reflect.Value{}, nil, fmt.Errorf("%w: nesting exceeds %d", ErrContextLimit, MaxContextDepth)
	}
	b.nodes++
	if b.nodes > MaxContextNodes {
		return reflect.Value{}, nil, fmt.Errorf("%w: more than %d values", ErrContextLimit, MaxContextNodes)
	}
	if !v.IsValid() {
		return reflect.ValueOf(nil), nil, nil
	}
	var visits []visit
	for v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.ValueOf(nil), nil, nil
		}
		if v.Kind() == reflect.Pointer {
			key := visit{typ: v.Type(), ptr: v.Pointer()}
			if b.seen[key] {
				return reflect.Value{}, nil, fmt.Errorf("%w: cyclic pointer graph", ErrContextLimit)
			}
			b.seen[key] = true
			visits = append(visits, key)
		}
		v = v.Elem()
	}
	defer func() {
		for _, key := range visits {
			delete(b.seen, key)
		}
	}()

	if v.CanInterface() {
		switch typed := v.Interface().(type) {
		case hostsyntax.Encoded:
			text := typed.String()
			val, _, err := b.normalize(reflect.ValueOf(text), depth)
			if err != nil {
				return reflect.Value{}, nil, err
			}
			if b.collectProv && text != "" {
				b.hasProv = true
				return val, provValue{text: text, spans: []EmittedValue{{Start: 0, End: len(text), Value: typed}}}, nil
			}
			return val, text, nil
		case ComposedValue:
			val, _, err := b.normalize(reflect.ValueOf(typed.text), depth)
			if err != nil {
				return reflect.Value{}, nil, err
			}
			if b.collectProv && typed.text != "" && (len(typed.spans) > 0 || typed.hasDynamicSubSpans) {
				b.hasProv = true
				return val, provValue(typed), nil
			}
			return val, typed.text, nil
		}
	}
	switch v.Kind() {
	case reflect.Bool:
		val := v.Bool()
		return reflect.ValueOf(val), val, nil
	case reflect.String:
		if err := b.addBytes(v.Len()); err != nil {
			return reflect.Value{}, nil, err
		}
		val := v.String()
		return reflect.ValueOf(val), val, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		val := v.Int()
		return reflect.ValueOf(val), val, nil
	case reflect.Uint, reflect.Uint8, reflect.Uint32, reflect.Uint64, reflect.Uint16, reflect.Uintptr:
		val := v.Uint()
		return reflect.ValueOf(val), val, nil
	case reflect.Float32, reflect.Float64:
		val := v.Float()
		return reflect.ValueOf(val), val, nil
	case reflect.Map:
		return b.normalizeMap(v, depth)
	case reflect.Slice, reflect.Array:
		return b.normalizeList(v, depth)
	case reflect.Struct:
		return b.normalizeStruct(v, depth)
	default:
		return reflect.Value{}, nil, fmt.Errorf("%w: unsupported value type %s", ErrContextLimit, v.Type())
	}
}

func (b *contextBudget) normalizeMap(v reflect.Value, depth int) (reflect.Value, any, error) {
	if v.Type().Key().Kind() != reflect.String {
		return reflect.Value{}, nil, fmt.Errorf("%w: map key type %s is not string", ErrContextLimit, v.Type().Key())
	}
	limit := MaxCollectionItems
	if depth == 0 {
		limit = MaxContextEntries
	}
	if v.Len() > limit {
		return reflect.Value{}, nil, fmt.Errorf("%w: map has %d entries", ErrContextLimit, v.Len())
	}
	out := make(map[string]any, v.Len())
	var provOut map[string]any
	if b.collectProv {
		provOut = make(map[string]any, v.Len())
	}
	iter := v.MapRange()
	for iter.Next() {
		key := iter.Key().String()
		if depth == 0 && key == execStateKey {
			return reflect.Value{}, nil, fmt.Errorf("%w: reserved context key %q", ErrContextLimit, key)
		}
		if err := b.addBytes(len(key)); err != nil {
			return reflect.Value{}, nil, err
		}
		item, itemProv, err := b.normalize(iter.Value(), depth+1)
		if err != nil {
			return reflect.Value{}, nil, err
		}
		out[key] = valueInterface(item)
		if provOut != nil {
			provOut[key] = itemProv
		}
	}
	return reflect.ValueOf(out), provOut, nil
}

func (b *contextBudget) addBytes(count int) error {
	b.bytes += count
	if b.bytes > MaxContextBytes {
		return fmt.Errorf("%w: strings exceed %d bytes", ErrContextLimit, MaxContextBytes)
	}
	return nil
}

func (b *contextBudget) normalizeList(v reflect.Value, depth int) (reflect.Value, any, error) {
	if v.Len() > MaxCollectionItems {
		return reflect.Value{}, nil, fmt.Errorf("%w: collection has %d items", ErrContextLimit, v.Len())
	}
	out := make([]any, v.Len())
	var provOut []any
	if b.collectProv {
		provOut = make([]any, v.Len())
	}
	for i := 0; i < v.Len(); i++ {
		item, itemProv, err := b.normalize(v.Index(i), depth+1)
		if err != nil {
			return reflect.Value{}, nil, err
		}
		out[i] = valueInterface(item)
		if provOut != nil {
			provOut[i] = itemProv
		}
	}
	return reflect.ValueOf(out), provOut, nil
}

func (b *contextBudget) normalizeStruct(v reflect.Value, depth int) (reflect.Value, any, error) {
	out := make(map[string]any)
	var provOut map[string]any
	if b.collectProv {
		provOut = make(map[string]any)
	}
	typ := v.Type()
	exported := 0
	for i := 0; i < v.NumField(); i++ {
		field := typ.Field(i)
		if !field.IsExported() {
			continue
		}
		exported++
		if err := b.addBytes(len(field.Name)); err != nil {
			return reflect.Value{}, nil, err
		}
		item, itemProv, err := b.normalize(v.Field(i), depth+1)
		if err != nil {
			return reflect.Value{}, nil, err
		}
		value := valueInterface(item)
		out[field.Name] = value
		if provOut != nil {
			provOut[field.Name] = itemProv
		}
		for _, tagName := range []string{"json", "yaml"} {
			if alias := strings.Split(field.Tag.Get(tagName), ",")[0]; alias != "" && alias != "-" {
				if err := b.addBytes(len(alias)); err != nil {
					return reflect.Value{}, nil, err
				}
				out[alias] = value
				if provOut != nil {
					provOut[alias] = itemProv
				}
			}
		}
	}
	if exported == 0 && v.NumField() > 0 {
		return reflect.Value{}, nil, fmt.Errorf("%w: struct %s exposes no data fields", ErrContextLimit, typ)
	}
	return reflect.ValueOf(out), provOut, nil
}

func valueInterface(v reflect.Value) any {
	if !v.IsValid() {
		return nil
	}
	return v.Interface()
}
