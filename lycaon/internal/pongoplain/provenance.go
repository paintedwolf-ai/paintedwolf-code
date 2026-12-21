package pongoplain

import (
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"weak"

	"github.com/flosch/pongo2/v6"

	"github.com/lycaon/lycaon/internal/hostsyntax"
)

const emitTagName = "_pw_emit"

// ComposedValue carries pre-rendered text together with the sealed
// hostsyntax.Encoded values that were actually interpolated into that text. In
// template contexts it normalizes to an ordinary string so comparisons,
// truthiness, and filters behave identically whether output observation is
// active or not; its provenance is credited only when the template actually
// emits this field.
type ComposedValue struct {
	text   string
	values []hostsyntax.Encoded
}

// ComposedText attaches emitted hostsyntax.Encoded values to composed text.
func ComposedText(text string, values ...hostsyntax.Encoded) ComposedValue {
	if len(values) == 0 {
		return ComposedValue{text: text}
	}
	return ComposedValue{text: text, values: append([]hostsyntax.Encoded(nil), values...)}
}

// provValue is an unexported provenance carrier used only in the observer
// template pass. Its String method returns text without recording credit;
// credit is granted strictly when pongo2's own evaluation of an output node
// ({{ expr }} or firstof) produces a provValue.
type provValue struct {
	text   string
	values []hostsyntax.Encoded
}

func (v provValue) String() string { return v.text }

// unwrapProv converts any provValue (or container holding provValues) back to
// ordinary Go strings so conditional comparisons (==, !=, IsTrue, filters) in
// trackedIfNode and trackedCompareBlockNode preserve exact ordinary string
// semantics during the observer pass.
func unwrapProv(v any) any {
	switch x := v.(type) {
	case provValue:
		return x.text
	case *pongo2.Value:
		if x == nil {
			return nil
		}
		if pv, ok := x.Interface().(provValue); ok {
			return pongo2.AsValue(pv.text)
		}
		return x
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			if k == execStateKey {
				out[k] = item
				continue
			}
			out[k] = unwrapProv(item)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = unwrapProv(item)
		}
		return out
	default:
		return v
	}
}

func plainExecutionContext(ctx *pongo2.ExecutionContext) *pongo2.ExecutionContext {
	pub := make(pongo2.Context, len(ctx.Public))
	for k, v := range ctx.Public {
		if k == execStateKey {
			pub[k] = v
			continue
		}
		pub[k] = unwrapProv(v)
	}
	priv := make(pongo2.Context, len(ctx.Private))
	for k, v := range ctx.Private {
		priv[k] = unwrapProv(v)
	}
	return &pongo2.ExecutionContext{
		Public:     pub,
		Private:    priv,
		Autoescape: ctx.Autoescape,
	}
}

// filterJoinPreservingProv matches pongo2's builtin join filter byte-for-byte
// and carries element provValues forward when joining slices in the observer
// pass. Normal renders never contain provValue and return a plain string.
func filterJoinPreservingProv(in *pongo2.Value, param *pongo2.Value) (*pongo2.Value, *pongo2.Error) {
	if !in.CanSlice() {
		return in, nil
	}
	sep := param.String()
	sl := make([]string, 0, in.Len())
	var carried []hostsyntax.Encoded
	for i := 0; i < in.Len(); i++ {
		elem := in.Index(i)
		if pv, ok := elem.Interface().(provValue); ok {
			carried = append(carried, pv.values...)
		}
		sl = append(sl, elem.String())
	}
	joined := strings.Join(sl, sep)
	if len(carried) > 0 && joined != "" {
		return pongo2.AsValue(provValue{text: joined, values: carried}), nil
	}
	return pongo2.AsValue(joined), nil
}

type trackedEmitNode struct {
	expr pongo2.IEvaluator
}

func (node *trackedEmitNode) Execute(ctx *pongo2.ExecutionContext, writer pongo2.TemplateWriter) *pongo2.Error {
	state, stateErr := requireExecState(ctx)
	if stateErr != nil {
		return stateErr
	}
	state.step()
	val, err := node.expr.Evaluate(ctx)
	if err != nil {
		return err
	}
	if state.provActive {
		if pv, ok := val.Interface().(provValue); ok {
			state.emitted = append(state.emitted, pv.values...)
		}
	}
	_, _ = writer.WriteString(val.String())
	return nil
}

func parseTrackedEmitTag(_ *pongo2.Parser, _ *pongo2.Token, arguments *pongo2.Parser) (pongo2.INodeTag, *pongo2.Error) {
	expr, err := arguments.ParseExpression()
	if err != nil {
		return nil, err
	}
	if arguments.Remaining() > 0 {
		return nil, arguments.Error("Malformed '_pw_emit'-tag arguments.", nil)
	}
	return &trackedEmitNode{expr: expr}, nil
}

// rewriteEmitTags replaces every {{ expr }} outside comments and {% raw %}
// blocks with {% _pw_emit expr %} for the lazy provenance observer template.
func rewriteEmitTags(source string) string {
	var b strings.Builder
	b.Grow(len(source) + 64)
	opaqueEnd := ""
	for i := 0; i < len(source); {
		if opaqueEnd != "" {
			tagIdx := strings.Index(source[i:], "{%")
			if tagIdx < 0 {
				b.WriteString(source[i:])
				break
			}
			start := i + tagIdx
			endRel := strings.Index(source[start+2:], "%}")
			if endRel < 0 {
				b.WriteString(source[i:])
				break
			}
			end := start + 2 + endRel
			b.WriteString(source[i : end+2])
			_, tag, _ := parseTagHeader(source[start+2:end], start+2)
			if tag == opaqueEnd {
				opaqueEnd = ""
			}
			i = end + 2
			continue
		}

		next := -1
		kind := byte(0)
		for _, probe := range []struct {
			delim string
			kind  byte
		}{{"{{", '{'}, {"{%", '%'}, {"{#", '#'}} {
			if idx := strings.Index(source[i:], probe.delim); idx >= 0 {
				pos := i + idx
				if next < 0 || pos < next {
					next = pos
					kind = probe.kind
				}
			}
		}
		if next < 0 {
			b.WriteString(source[i:])
			break
		}
		b.WriteString(source[i:next])
		switch kind {
		case '#':
			closeRel := strings.Index(source[next+2:], "#}")
			if closeRel < 0 {
				b.WriteString(source[next:])
				return b.String()
			}
			end := next + 2 + closeRel + 2
			b.WriteString(source[next:end])
			i = end
		case '%':
			closeRel := strings.Index(source[next+2:], "%}")
			if closeRel < 0 {
				b.WriteString(source[next:])
				return b.String()
			}
			end := next + 2 + closeRel
			b.WriteString(source[next : end+2])
			_, tag, _ := parseTagHeader(source[next+2:end], next+2)
			if tag == "raw" {
				opaqueEnd = "endraw"
			}
			i = end + 2
		case '{':
			closeRel := strings.Index(source[next+2:], "}}")
			if closeRel < 0 {
				b.WriteString(source[next:])
				return b.String()
			}
			end := next + 2 + closeRel
			inner := strings.TrimSpace(source[next+2 : end])
			b.WriteString("{% ")
			b.WriteString(emitTagName)
			b.WriteByte(' ')
			b.WriteString(inner)
			b.WriteString(" %}")
			i = end + 2
		}
	}
	return b.String()
}

type observerSourceLoader struct {
	base *composedSetLoader
}

func (l *observerSourceLoader) Abs(base, name string) string {
	return l.base.inner.Abs(base, name)
}

func (l *observerSourceLoader) Get(path string) (io.Reader, error) {
	if cached, ok := l.base.sources.Load(path); ok {
		return strings.NewReader(rewriteEmitTags(cached.(string))), nil
	}
	r, err := l.base.inner.Get(path)
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	src := string(raw)
	l.base.sources.Store(path, src)
	return strings.NewReader(rewriteEmitTags(src)), nil
}

var observerTemplates sync.Map // weak.Pointer[pongo2.Template] -> *pongo2.Template

func resolveTemplateLoader(tpl *pongo2.Template) *composedSetLoader {
	probeKey := fmt.Sprintf("%s%d", setProbePrefix, setProbeSeq.Add(1))
	var captured *composedSetLoader
	setProbeSlots.Store(probeKey, &captured)
	defer setProbeSlots.Delete(probeKey)

	_, _, _ = (&pongo2.Error{
		Template: tpl,
		Filename: probeKey,
		Line:     1,
	}).RawLine()
	return captured
}

func observerTemplateFor(tpl *pongo2.Template) (*pongo2.Template, error) {
	key := weak.Make(tpl)
	if cached, ok := observerTemplates.Load(key); ok {
		return cached.(*pongo2.Template), nil
	}
	loader := resolveTemplateLoader(tpl)
	if loader == nil {
		return nil, nil
	}
	path, ok := templateName(tpl)
	if !ok || path == "" {
		path = loader.firstPath()
	}
	if path == "" {
		return nil, nil
	}
	obsSet, err := newObserverSet(loader)
	if err != nil {
		return nil, err
	}
	obsTpl, err := obsSet.FromFile(path)
	if err != nil {
		return nil, err
	}
	if _, loaded := observerTemplates.LoadOrStore(key, obsTpl); !loaded {
		runtime.AddCleanup(tpl, func(k weak.Pointer[pongo2.Template]) { observerTemplates.Delete(k) }, key)
	}
	return obsTpl, nil
}

func newObserverSet(base *composedSetLoader) (*pongo2.TemplateSet, error) {
	bans, err := bansFor(base.profile)
	if err != nil {
		return nil, err
	}
	wrapped := &composedSetLoader{
		inner:   &observerSourceLoader{base: base},
		profile: base.profile,
	}
	set := pongo2.NewSet("painted-wolf-observer", wrapped)
	wrapped.set = set
	for _, tag := range bans {
		if tag == emitTagName {
			continue
		}
		if err := set.BanTag(tag); err != nil {
			return nil, fmt.Errorf("pongoplain: observer ban tag %q: %w", tag, err)
		}
	}
	for _, filter := range bannedFilters {
		if err := set.BanFilter(filter); err != nil {
			return nil, fmt.Errorf("pongoplain: observer ban filter %q: %w", filter, err)
		}
	}
	return set, nil
}
