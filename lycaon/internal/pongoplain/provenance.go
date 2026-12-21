package pongoplain

import (
	"fmt"
	"io"
	"strings"

	"github.com/flosch/pongo2/v6"

	"github.com/lycaon/lycaon/internal/hostsyntax"
)

const emitTagName = "_pw_emit"

// EmittedValue records one sealed hostsyntax.Encoded value and the exact byte
// span [Start, End) of its emission within a rendered string.
type EmittedValue struct {
	Start int
	End   int
	Value hostsyntax.Encoded
}

// ComposedValue carries pre-rendered text together with the sealed
// hostsyntax.Encoded values and their exact byte spans [Start, End) within
// text. In template contexts it normalizes to an ordinary string so
// comparisons, truthiness, and filters behave identically whether output
// observation is active or not; its provenance is credited only when the
// template actually emits this field, at the shifted output byte offsets.
type ComposedValue struct {
	text  string
	spans []EmittedValue
}

// ComposedSpans attaches emitted hostsyntax.Encoded spans (relative to text) to
// composed text. Spans outside [0, len(text)] or with nil Value are ignored.
func ComposedSpans(text string, spans ...EmittedValue) ComposedValue {
	if len(spans) == 0 || text == "" {
		return ComposedValue{text: text}
	}
	valid := make([]EmittedValue, 0, len(spans))
	for _, s := range spans {
		if s.Value == nil || s.Start < 0 || s.End <= s.Start || s.End > len(text) {
			continue
		}
		valid = append(valid, s)
	}
	return ComposedValue{text: text, spans: valid}
}

// provValue is an unexported provenance carrier used only in the observer
// template pass. Its String method returns text without recording credit;
// credit is granted strictly when pongo2's own evaluation of an output node
// ({{ expr }} or firstof) produces a provValue.
type provValue struct {
	text  string
	spans []EmittedValue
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

func plainExecutionContext(state *executionState, ctx *pongo2.ExecutionContext) *pongo2.ExecutionContext {
	var priv pongo2.Context
	if len(ctx.Private) > 0 {
		priv = make(pongo2.Context, len(ctx.Private))
		for k, v := range ctx.Private {
			priv[k] = unwrapProv(v)
		}
	}
	return &pongo2.ExecutionContext{
		Public:     state.plainPublic,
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
	var carried []EmittedValue
	offset := 0
	for i := 0; i < in.Len(); i++ {
		if i > 0 {
			offset += len(sep)
		}
		elem := in.Index(i)
		elemText := elem.String()
		if pv, ok := elem.Interface().(provValue); ok {
			for _, s := range pv.spans {
				carried = append(carried, EmittedValue{
					Start: offset + s.Start,
					End:   offset + s.End,
					Value: s.Value,
				})
			}
		}
		sl = append(sl, elemText)
		offset += len(elemText)
	}
	joined := strings.Join(sl, sep)
	if len(carried) > 0 && joined != "" {
		return pongo2.AsValue(provValue{text: joined, spans: carried}), nil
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
	base := 0
	if state.obsBuf != nil {
		base = state.obsBuf.Len()
	}
	if state.provActive {
		if pv, ok := val.Interface().(provValue); ok {
			for _, s := range pv.spans {
				state.emitted = append(state.emitted, EmittedValue{
					Start: base + s.Start,
					End:   base + s.End,
					Value: s.Value,
				})
			}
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
	if cached, ok := loader.obsTpls.Load(path); ok {
		return cached.(*pongo2.Template), nil
	}
	loader.obsOnce.Do(func() {
		loader.obsSet, loader.obsErr = newObserverSet(loader)
	})
	if loader.obsErr != nil {
		return nil, loader.obsErr
	}
	obsTpl, err := loader.obsSet.FromFile(path)
	if err != nil {
		return nil, err
	}
	actual, _ := loader.obsTpls.LoadOrStore(path, obsTpl)
	return actual.(*pongo2.Template), nil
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
