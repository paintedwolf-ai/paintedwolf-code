package managedwrite

import (
	"reflect"
	"slices"
	"strings"

	"github.com/itchyny/gojq"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// The ways an expression can need more of a secret than its place, as
// SECRET_VALUE_OPAQUE states them.
const (
	problemInspects  = "inspects"
	problemDefines   = "defines"
	problemKey       = "key"
	problemEncoding  = "encoding"
	problemStructure = "structure"
	problemUnused    = "unused"
)

// problemFlags has none for problemInspects, which the refusal states by default.
var problemFlags = map[string]string{
	problemDefines:   "secret_expression_defines",
	problemKey:       "secret_expression_key",
	problemEncoding:  "secret_expression_encoding",
	problemStructure: "secret_expression_structure",
	problemUnused:    "secret_expression_unused",
}

// The functions a checked program calls in place of jq's own.
const (
	EncodeFunction = "_secret_encode"
	SameFunction   = "_secret_same"
)

// placing lists the functions that move or keep a value without reading it,
// and how many arguments each takes at most.
var placing = map[string]int{
	"select": 1, "map": 1, "map_values": 1, "del": 1, "empty": 0, "not": 0,
	"first": 1, "last": 1, "any": 1, "all": 1, "add": 1, "join": 1, "recurse": 0,
	"values": 0, "nulls": 0, "strings": 0, "arrays": 0, "objects": 0, "scalars": 0,
	"iterables": 0, "booleans": 0, "numbers": 0, "type": 0,
}

// encodings are jq's encodings whose result every later screen recognizes.
var encodings = []string{"@text", "@json", "@base64", "@uri"}

// composer checks that a program only places its secrets, and rewrites what
// needs the value itself, an encoding or a comparison, to the host's functions.
type composer struct {
	// secrets are the variables that hold a reference, with their $.
	secrets map[string]bool
	placed  map[string]bool
	// compared holds the references of comparisons, by the text that has them.
	compared []string
	written  []string
	// mark marks the complete references in a text of the program.
	mark func(string) string
	// command is the one that runs the program.
	command string
}

// composeProgram returns the program to run in place of query. Every complete
// reference in a text of the program is followed by mark.
func composeProgram(query, mark string, variables []SecretVariable) (string, *composer, error) {
	c := &composer{command: "yq", secrets: map[string]bool{}, placed: map[string]bool{}, mark: func(text string) string { return markReferences(text, mark) }}
	for _, v := range variables {
		c.secrets["$"+v.Name] = true
	}
	q, err := gojq.Parse(query)
	if err != nil {
		return "", nil, rejectQuery(query, err)
	}
	if err := c.check(q, false); err != nil {
		return "", nil, err
	}
	for _, v := range variables {
		if !c.placed["$"+v.Name] {
			return "", nil, expressionReject(c.command, problemUnused, "$"+v.Name, "$"+v.Name)
		}
	}
	return q.String(), c, nil
}

// PlaceSecrets returns the program to run in place of query for command: it
// only places the secrets that mark finds in its texts and that names hold,
// and calls the host's functions for an encoding or a comparison of one.
func PlaceSecrets(command, query string, mark func(string) string, names []string) (string, error) {
	c := &composer{command: command, secrets: map[string]bool{}, placed: map[string]bool{}, mark: mark}
	for _, name := range names {
		c.secrets["$"+name] = true
	}
	c.secrets["env"] = c.secrets["$ENV"]
	q, err := gojq.Parse(query)
	if err != nil || !c.carries(q) {
		// The command words its own syntax errors.
		return query, nil
	}
	if err := c.check(q, false); err != nil {
		return "", err
	}
	return q.String(), nil
}

// NamesSecret reports a complete reference in text.
func NamesSecret(text string) bool { return secretmatch.ContainsReferenceToken(text) }

func expressionReject(command, problem, expression, variable string) error {
	data := map[string]any{
		"command":           command,
		"native_command":    command,
		"secret_expression": expression,
		"secret_variable":   strings.TrimPrefix(variable, "$"),
	}
	if flag := problemFlags[problem]; flag != "" {
		data[flag] = true
	}
	return &toolrejection.ToolReject{Code: policycode.SecretValueOpaque, NoFallback: true, Data: data}
}

func (c *composer) reject(problem string, at interface{ String() string }) error {
	variable := ""
	if names := carriedNames(at, c.secrets); len(names) > 0 {
		variable = names[0]
	}
	return expressionReject(c.command, problem, at.String(), variable)
}

// carries reports whether part names a secret.
func (c *composer) carries(part any) bool {
	return len(carriedNames(part, c.secrets)) > 0 || len(referenceTexts(part)) > 0
}

// check admits q. held says whether its input can hold a secret already; only
// then, or when q names a secret, is anything restricted.
func (c *composer) check(q *gojq.Query, held bool) error {
	if q == nil || !held && !c.carries(q) {
		return nil
	}
	if q.Meta != nil || len(q.Imports) > 0 || len(q.FuncDefs) > 0 {
		return c.reject(problemDefines, q)
	}
	switch q.Op {
	case 0:
		return c.term(q.Term, held)
	case gojq.OpPipe:
		if err := c.check(q.Left, held); err != nil {
			return err
		}
		if len(q.Patterns) > 0 {
			for _, p := range q.Patterns {
				if p.Name == "" {
					return c.reject(problemInspects, q)
				}
				if held || c.carries(q.Left) {
					c.secrets[p.Name] = true
				}
			}
			return c.check(q.Right, held)
		}
		return c.check(q.Right, held || c.carries(q.Left) && !selects(q.Left))
	case gojq.OpEq, gojq.OpNe:
		return c.compare(q, held)
	case gojq.OpAssign, gojq.OpModify, gojq.OpUpdateAdd, gojq.OpUpdateAlt,
		gojq.OpComma, gojq.OpAdd, gojq.OpAlt, gojq.OpAnd, gojq.OpOr:
		if err := c.check(q.Left, held); err != nil {
			return err
		}
		return c.check(q.Right, held)
	default:
		return c.reject(problemInspects, q)
	}
}

// selects reports whether q only chooses what passes.
func selects(q *gojq.Query) bool {
	return q.Op == 0 && q.Term.Type == gojq.TermTypeFunc && q.Term.Func.Name == "select" && len(q.Term.SuffixList) == 0
}

// compare hands a comparison that may meet a secret to the host's own, which
// puts the values in on both sides, so the answer is never about a stand-in.
func (c *composer) compare(q *gojq.Query, held bool) error {
	c.compared = append(c.compared, c.referencesOf(q)...)
	before := len(c.written)
	for _, side := range []*gojq.Query{q.Left, q.Right} {
		if err := c.check(side, held); err != nil {
			return err
		}
	}
	c.written = c.written[:before]
	*q = gojq.Query{Term: call(SameFunction, literal(q.Op.String()), q.Left, q.Right)}
	return nil
}

func (c *composer) term(t *gojq.Term, held bool) error {
	base := *t
	base.SuffixList = nil
	sliced := held || c.carries(&base)
	for _, suffix := range t.SuffixList {
		if suffix.Index != nil {
			if err := c.index(suffix.Index, t, sliced); err != nil {
				return err
			}
		}
	}
	switch t.Type {
	case gojq.TermTypeIdentity, gojq.TermTypeRecurse, gojq.TermTypeNull, gojq.TermTypeTrue, gojq.TermTypeFalse, gojq.TermTypeNumber:
		return nil
	case gojq.TermTypeUnary:
		if signedNumber(t) {
			return nil
		}
		return c.reject(problemInspects, t)
	case gojq.TermTypeIndex:
		return c.index(t.Index, t, held)
	case gojq.TermTypeFunc:
		return c.function(t, held)
	case gojq.TermTypeObject:
		return c.object(t.Object, held)
	case gojq.TermTypeArray:
		return c.check(t.Array.Query, held)
	case gojq.TermTypeQuery:
		return c.check(t.Query, held)
	case gojq.TermTypeIf:
		return c.branches(t.If, held)
	case gojq.TermTypeString:
		return c.text(t, "@text", held)
	case gojq.TermTypeFormat:
		if !slices.Contains(encodings, t.Format) {
			return c.reject(problemEncoding, t)
		}
		if t.Str != nil {
			return c.text(t, t.Format, held)
		}
		become(t, call(EncodeFunction, literal(t.Format)))
		return nil
	default:
		return c.reject(problemInspects, t)
	}
}

// index keeps secrets out of names and positions, and a held text whole.
func (c *composer) index(x *gojq.Index, at *gojq.Term, held bool) error {
	switch {
	case c.carries(x):
		return c.reject(problemKey, at)
	case held && x.IsSlice:
		return c.reject(problemInspects, at)
	case held && (!constant(x.Start) || x.Str != nil && x.Str.Queries != nil):
		return c.reject(problemKey, at)
	default:
		return nil
	}
}

// constant reports a name or number that the program states itself.
func constant(q *gojq.Query) bool {
	if q == nil {
		return true
	}
	if q.Op != 0 || len(q.Term.SuffixList) > 0 {
		return false
	}
	switch q.Term.Type {
	case gojq.TermTypeNumber:
		return true
	case gojq.TermTypeUnary:
		return signedNumber(q.Term)
	case gojq.TermTypeString:
		return q.Term.Str.Queries == nil
	case gojq.TermTypeFunc:
		return strings.HasPrefix(q.Term.Func.Name, "$")
	default:
		return false
	}
}

// signedNumber reports a sign before a number. Before anything else it is a
// calculation.
func signedNumber(t *gojq.Term) bool {
	for t.Type == gojq.TermTypeUnary && len(t.SuffixList) == 0 {
		t = t.Unary.Term
	}
	return t.Type == gojq.TermTypeNumber && len(t.SuffixList) == 0
}

func (c *composer) function(t *gojq.Term, held bool) error {
	name, args := t.Func.Name, t.Func.Args
	if strings.HasPrefix(name, "$") || c.secrets[name] {
		if c.secrets[name] {
			c.placed[name] = true
			c.written = append(c.written, name)
		}
		return nil
	}
	if format := map[string]string{"tostring": "@text", "tojson": "@json"}[name]; format != "" && len(args) == 0 {
		become(t, call(EncodeFunction, literal(format)))
		return nil
	}
	if name == "has" && len(args) == 1 && constant(args[0]) && !c.carries(args[0]) {
		return nil
	}
	if most, ok := placing[name]; !ok || len(args) > most {
		return c.reject(problemInspects, t)
	}
	for _, arg := range args {
		if err := c.check(arg, held); err != nil {
			return err
		}
	}
	return nil
}

func (c *composer) object(o *gojq.Object, held bool) error {
	for _, member := range o.KeyVals {
		if member.Val == nil && c.secrets[member.Key] {
			c.placed[member.Key] = true
			c.written = append(c.written, member.Key)
			continue
		}
		name := *member
		name.Val = nil
		if c.carries(&name) || held && (!constant(member.KeyQuery) || member.KeyString != nil && member.KeyString.Queries != nil) {
			return c.reject(problemKey, &name)
		}
		if err := c.check(member.Val, held); err != nil {
			return err
		}
	}
	return nil
}

func (c *composer) branches(branch *gojq.If, held bool) error {
	parts := []*gojq.Query{branch.Cond, branch.Then, branch.Else}
	for _, elif := range branch.Elif {
		parts = append(parts, elif.Cond, elif.Then)
	}
	for _, part := range parts {
		if err := c.check(part, held); err != nil {
			return err
		}
	}
	return nil
}

// text encodes what a string takes in, and marks the references it states.
func (c *composer) text(t *gojq.Term, format string, held bool) error {
	t.Str.Str = c.marked(t.Str.Str)
	for _, piece := range t.Str.Queries {
		if piece.Term.Str != nil {
			piece.Term.Str.Str = c.marked(piece.Term.Str.Str)
			continue
		}
		inner := piece.Term.Query
		if err := c.check(inner, held); err != nil {
			return err
		}
		piece.Term.Query = &gojq.Query{Left: inner, Op: gojq.OpPipe, Right: &gojq.Query{Term: call(EncodeFunction, literal(format))}}
	}
	t.Type, t.Format = gojq.TermTypeString, ""
	return nil
}

func (c *composer) marked(text string) string {
	c.written = append(c.written, referenceIDs(text)...)
	return c.mark(text)
}

// referencesOf lists the secrets q names, by variable or reference.
func (c *composer) referencesOf(q *gojq.Query) []string {
	out := carriedNames(q, c.secrets)
	for _, text := range referenceTexts(q) {
		out = append(out, referenceIDs(text)...)
	}
	return out
}

func referenceIDs(text string) []string {
	var ids []string
	secretmatch.ReplaceReferenceTokens(text, func(id string) string {
		ids = append(ids, id)
		return ""
	})
	return ids
}

func call(name string, args ...*gojq.Query) *gojq.Term {
	return &gojq.Term{Type: gojq.TermTypeFunc, Func: &gojq.Func{Name: name, Args: args}}
}

func literal(text string) *gojq.Query {
	return &gojq.Query{Term: &gojq.Term{Type: gojq.TermTypeString, Str: &gojq.String{Str: text}}}
}

// become replaces what t computes and keeps what follows it.
func become(t, with *gojq.Term) {
	with.SuffixList = t.SuffixList
	*t = *with
}

// carriedNames lists the variables of names that part uses.
func carriedNames(part any, names map[string]bool) []string {
	var out []string
	visit(reflect.ValueOf(part), func(node any) {
		switch node := node.(type) {
		case *gojq.Func:
			if names[node.Name] {
				out = append(out, node.Name)
			}
		case *gojq.ObjectKeyVal:
			if node.Val == nil && names[node.Key] {
				out = append(out, node.Key)
			}
		}
	})
	return out
}

// referenceTexts lists the texts of part that state a reference.
func referenceTexts(part any) []string {
	var out []string
	visit(reflect.ValueOf(part), func(node any) {
		if s, ok := node.(*gojq.String); ok && secretmatch.ContainsReferenceToken(s.Str) {
			out = append(out, s.Str)
		}
	})
	return out
}

// visit calls each for every node of a syntax tree, so a kind of node that is
// added to the language is not passed over.
func visit(v reflect.Value, each func(node any)) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			each(v.Interface())
			visit(v.Elem(), each)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				visit(v.Field(i), each)
			}
		}
	case reflect.Slice:
		for i := range v.Len() {
			visit(v.Index(i), each)
		}
	}
}
