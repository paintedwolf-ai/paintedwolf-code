package pongoplain

import (
	"fmt"
	"io"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"weak"

	"github.com/flosch/pongo2/v6"

	"github.com/lycaon/lycaon/internal/hostsyntax"
)

// provScopeKey carries the active shadow provenance scope in pongo2.Context.
// Like execStateKey, it lexes as TokenNumber in templates so template
// expressions cannot reference or shadow it.
const provScopeKey = "1"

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

type provLeaf struct {
	values []hostsyntax.Encoded
}

type provScope struct {
	parent   *provScope
	bindings map[string]any
}

func newProvScope(parent *provScope) *provScope {
	return &provScope{parent: parent, bindings: map[string]any{}}
}

func (s *provScope) lookup(name string) (any, bool) {
	for cur := s; cur != nil; cur = cur.parent {
		if v, ok := cur.bindings[name]; ok {
			return v, true
		}
	}
	return nil, false
}

func (s *provScope) set(name string, v any) {
	if s.bindings == nil {
		s.bindings = map[string]any{}
	}
	s.bindings[name] = v
}

func provScopeFromContext(ctx *pongo2.ExecutionContext) *provScope {
	if s, ok := ctx.Private[provScopeKey].(*provScope); ok {
		return s
	}
	if s, ok := ctx.Public[provScopeKey].(*provScope); ok {
		return s
	}
	return nil
}

func collectProvValues(node any, out *[]hostsyntax.Encoded) {
	switch v := node.(type) {
	case provLeaf:
		*out = append(*out, v.values...)
	case []any:
		for _, item := range v {
			collectProvValues(item, out)
		}
	}
}

func resolvePathProv(scope *provScope, expr string) any {
	expr = strings.TrimSpace(expr)
	if scope == nil || expr == "" {
		return nil
	}
	// Strip balanced outer parentheses if present.
	for strings.HasPrefix(expr, "(") && strings.HasSuffix(expr, ")") {
		inner := strings.TrimSpace(expr[1 : len(expr)-1])
		if inner == "" {
			break
		}
		expr = inner
	}
	parts := strings.Split(expr, ".")
	if len(parts) == 0 {
		return nil
	}
	cur, ok := scope.lookup(strings.TrimSpace(parts[0]))
	if !ok || cur == nil {
		return nil
	}
	for _, seg := range parts[1:] {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			return nil
		}
		switch container := cur.(type) {
		case map[string]any:
			next, exists := container[seg]
			if !exists || next == nil {
				return nil
			}
			cur = next
		case []any:
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(container) {
				return nil
			}
			cur = container[idx]
			if cur == nil {
				return nil
			}
		default:
			return nil
		}
	}
	return cur
}

// splitFilterPipeline splits a pongo2 expression on top-level '|' outside
// quotes and parentheses.
func splitFilterPipeline(raw string) []string {
	var parts []string
	start := 0
	depth := 0
	var quote byte
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(raw) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		case '|':
			if depth == 0 {
				parts = append(parts, strings.TrimSpace(raw[start:i]))
				start = i + 1
			}
		}
	}
	parts = append(parts, strings.TrimSpace(raw[start:]))
	return parts
}

func resolveExprProv(ctx *pongo2.ExecutionContext, rawExpr string) any {
	scope := provScopeFromContext(ctx)
	if scope == nil {
		return nil
	}
	stages := splitFilterPipeline(strings.TrimSpace(rawExpr))
	if len(stages) == 0 || stages[0] == "" {
		return nil
	}
	cur := resolvePathProv(scope, stages[0])
	if len(stages) == 1 {
		return cur
	}
	// Evaluate primary truthiness once if a default filter appears.
	primaryTruthy := false
	primaryChecked := false
	for _, stage := range stages[1:] {
		name, arg, hasArg := strings.Cut(stage, ":")
		name = strings.TrimSpace(name)
		arg = strings.TrimSpace(arg)
		switch name {
		case "safe":
			// Preserves provenance verbatim.
		case "join":
			// Joining a slice emits every element's provenance.
			var flattened []hostsyntax.Encoded
			collectProvValues(cur, &flattened)
			if len(flattened) == 0 {
				cur = nil
			} else {
				cur = provLeaf{values: flattened}
			}
		case "default":
			if !hasArg {
				return nil
			}
			if !primaryChecked {
				primaryChecked = true
				primaryTruthy = evalExpressionTruthy(ctx, stages[0])
			}
			if !primaryTruthy {
				cur = resolvePathProv(scope, arg)
				primaryTruthy = evalExpressionTruthy(ctx, arg)
			}
		default:
			// Any other filter mutates or summarizes the string (e.g. length,
			// upper, lower) and does not preserve verbatim host provenance.
			return nil
		}
	}
	return cur
}

func evalExpressionTruthy(ctx *pongo2.ExecutionContext, rawExpr string) bool {
	if ctx == nil || strings.TrimSpace(rawExpr) == "" {
		return false
	}
	// Evaluate path in ctx.Private / ctx.Public without running filters.
	parts := strings.Split(strings.TrimSpace(rawExpr), ".")
	if len(parts) == 0 {
		return false
	}
	root := strings.TrimSpace(parts[0])
	if root == "" {
		return false
	}
	var cur any
	var found bool
	if v, ok := ctx.Private[root]; ok {
		cur, found = v, true
	} else if v, ok := ctx.Public[root]; ok {
		cur, found = v, true
	}
	if !found || cur == nil {
		return false
	}
	if pv, ok := cur.(*pongo2.Value); ok {
		cur = pv.Interface()
	}
	for _, seg := range parts[1:] {
		seg = strings.TrimSpace(seg)
		switch container := cur.(type) {
		case map[string]any:
			cur, found = container[seg]
			if !found {
				return false
			}
		case []any:
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(container) {
				return false
			}
			cur = container[idx]
		default:
			return false
		}
		if pv, ok := cur.(*pongo2.Value); ok {
			cur = pv.Interface()
		}
	}
	return pongo2.AsValue(cur).IsTrue()
}

type trackedEmitNode struct {
	expr    pongo2.IEvaluator
	rawExpr string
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
		if resolved := resolveExprProv(ctx, node.rawExpr); resolved != nil {
			collectProvValues(resolved, &state.emitted)
		}
	}
	_, _ = writer.WriteString(val.String())
	return nil
}

func parseTrackedEmitTag(_ *pongo2.Parser, _ *pongo2.Token, arguments *pongo2.Parser) (pongo2.INodeTag, *pongo2.Error) {
	rawExpr := tokenSource(arguments)
	expr, err := arguments.ParseExpression()
	if err != nil {
		return nil, err
	}
	if arguments.Remaining() > 0 {
		return nil, arguments.Error("Malformed '_pw_emit'-tag arguments.", nil)
	}
	return &trackedEmitNode{expr: expr, rawExpr: rawExpr}, nil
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
