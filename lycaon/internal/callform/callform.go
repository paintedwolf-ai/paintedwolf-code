// Package callform says which nodes that look like calls are calls. A grammar
// can parse a special form, a binding or quoted data with the node kind of a
// call. Every reader of calls asks here.
package callform

import (
	"iter"
	"strings"
)

// Tree is a syntax tree of named nodes numbered from its root, 0. A link that
// leads nowhere is 0, and the root's parent is negative.
type Tree interface {
	Kind(i int) string
	Parent(i int) int
	First(i int) int
	Next(i int) int
	Text(i int) string
}

// The kinds of declaration that a call runs.
const (
	Function = "function"
	Macro    = "macro"
	Event    = "event"
)

// runs names, per grammar, the call nodes that never run a function.
var runs = map[string]map[string]string{
	"julia":    {"macrocall_expression": Macro},
	"rust":     {"macro_invocation": Macro},
	"solidity": {"emit_statement": Event},
}

// Runs is the kind of declaration that a call node of a grammar runs.
func Runs(lang, node string) string {
	if kind := runs[lang][node]; kind != "" {
		return kind
	}
	return Function
}

// Apart reports a kind that has a call node of its own. Its names are apart
// from those of functions. A C macro is called as a function is.
func Apart(lang, kind string) bool {
	for _, own := range runs[lang] {
		if own == kind {
			return true
		}
	}
	return false
}

// special names, per grammar, the forms that parse as a call and are syntax.
var special = map[string]string{
	"clojure":    ". .. -> ->> and as-> binding case catch comment cond cond-> cond->> condp declare def definterface defmacro defmethod defmulti defn defn- defonce defprotocol defrecord deftype delay do doseq dosync dotimes doto extend-protocol extend-type finally fn for future if if-let if-not if-some import lazy-seq let letfn locking loop new ns or proxy quote recur reify set! some-> some->> throw try var when when-first when-let when-not when-some while with-open with-redefs",
	"commonlisp": "and block case ccase cond ctypecase declare defclass defconstant defgeneric define-compiler-macro define-condition define-method-combination define-modify-macro define-setf-expander define-symbol-macro defmacro defmethod defpackage defparameter defsetf defstruct deftype defun defvar destructuring-bind do do* dolist dotimes ecase etypecase eval-when flet function if in-package labels lambda let let* locally macrolet multiple-value-bind or prog1 progn quote return return-from setf setq symbol-macrolet tagbody the typecase unless unwind-protect when",
	"cpp":        "static_cast dynamic_cast const_cast reinterpret_cast",
	"elixir":     "alias case cond def defdelegate defexception defguard defguardp defimpl defmacro defmacrop defmodule defoverridable defp defprotocol defstruct for if import quote receive require try unless unquote unquote_splicing use with",
	"r":          "quote substitute expression",
	"scheme":     "define define-syntax define-values define-record-type define-library lambda case-lambda let let* letrec letrec* let-values let*-values let-syntax letrec-syntax parameterize guard do cond case if when unless begin and or set! quote quasiquote unquote unquote-splicing syntax-rules import export include include-ci cond-expand",
}

// Special lists a grammar's special forms.
func Special(lang string) iter.Seq[string] { return strings.FieldsSeq(special[lang]) }

func isSpecial(lang, name string) bool {
	for form := range Special(lang) {
		if form == name {
			return true
		}
	}
	return false
}

func has(list, name string) bool {
	for item := range strings.FieldsSeq(list) {
		if item == name {
			return true
		}
	}
	return false
}

// Judges reports whether some call nodes of a grammar are not calls.
func Judges(lang string) bool {
	return special[lang] != "" || has("bash groovy julia ocaml swift javascript typescript tsx", lang)
}

// IsCall reports whether node i, which has a call's node kind, is a call.
func IsCall(lang string, t Tree, i int) bool {
	first := t.First(i)
	switch lang {
	case "bash":
		return !arithmetic(t, i)
	case "groovy":
		// A class body holds only members, so this is a constructor's head.
		body := t.Parent(i)
		return body <= 0 || t.Kind(body) != "closure" || t.Parent(body) <= 0 || t.Kind(t.Parent(body)) != "class_definition"
	case "julia":
		return !juliaHead(t, i)
	case "ocaml":
		// A constructor builds a value.
		return !has("constructor_path tag", t.Kind(first))
	case "swift":
		// The grammar can parse a trailing closure as a second call of the
		// call it completes.
		suffix := t.Next(first)
		return first == 0 || t.Kind(first) != "call_expression" || suffix == 0 || t.Kind(t.First(suffix)) != "lambda_literal"
	case "clojure", "commonlisp", "scheme":
		if first == 0 || Quoted(t, i) || RecursiveBinding(lang, t, i) || formSyntax(lang, t, i) {
			return false
		}
		if !has("symbol sym_lit package_lit", t.Kind(first)) {
			return computedHead(lang, t, i)
		}
		return !isSpecial(lang, Head(lang, t, i))
	case "javascript", "typescript", "tsx", "vue":
		// import(…) loads a module.
		return first == 0 || t.Kind(first) != "import"
	case "cpp":
		if t.Kind(i) == "new_expression" {
			return !has("primitive_type sized_type_specifier", t.Kind(first))
		}
		name, _, _ := strings.Cut(t.Text(first), "<")
		return !isSpecial(lang, strings.TrimSpace(name))
	case "elixir":
		return first != 0 && !Quoted(t, i) && !isSpecial(lang, t.Text(first)) && !elixirHead(t, i)
	case "r":
		return first == 0 || !Quoted(t, i) && !isSpecial(lang, t.Text(first))
	}
	return true
}

// juliaHead reports the name and parameters of a definition, long or short,
// which can carry a return type and type constraints.
func juliaHead(t Tree, i int) bool {
	p := t.Parent(i)
	for p > 0 && has("where_expression typed_expression", t.Kind(p)) && t.First(p) == i {
		i, p = p, t.Parent(p)
	}
	return p > 0 && (t.Kind(p) == "signature" || t.Kind(p) == "assignment" && t.First(p) == i)
}

// elixirHead reports the name and parameters of a definition, which can carry
// a guard.
func elixirHead(t Tree, i int) bool {
	p := t.Parent(i)
	if p > 0 && t.Kind(p) == "binary_operator" && t.First(p) == i {
		i, p = p, t.Parent(p)
	}
	return p > 0 && t.Kind(p) == "arguments" && t.First(p) == i && t.Parent(p) > 0 &&
		has("def defp defmacro defmacrop defguard defguardp defdelegate", t.Text(t.First(t.Parent(p))))
}

// arithmetic reports a literal (( n )), which the grammar sometimes nests in
// two subshells around a command. Parentheses separated by whitespace open a
// real subshell.
func arithmetic(t Tree, i int) bool {
	inner := t.Parent(i)
	if inner <= 0 || t.Kind(inner) != "subshell" {
		return false
	}
	outer := t.Parent(inner)
	if outer <= 0 || t.Kind(outer) != "subshell" {
		return false
	}
	raw, command := t.Text(outer), t.Text(i)
	return len(raw) >= 4 && strings.HasPrefix(raw, "((") && strings.HasSuffix(raw, "))") &&
		strings.TrimSpace(raw[2:len(raw)-2]) == command && strings.Trim(command, "0123456789") == ""
}

// Quoted reports a node inside data, which is not evaluated.
// Quotation depth tracks quasiquote/syntax-quote nesting (+1) and
// unquote/unquote-splicing (-1) from outermost ancestor to innermost; an
// ordinary quote at depth 0 makes everything beneath it inert data.
func Quoted(t Tree, i int) bool {
	var chain [32]int
	ancestors := chain[:0]
	for p := t.Parent(i); p > 0; p = t.Parent(p) {
		ancestors = append(ancestors, p)
	}
	depth := 0
	for k := len(ancestors) - 1; k >= 0; k-- {
		p := ancestors[k]
		switch t.Kind(p) {
		case "quote", "quote_lit", "quoting_lit", "quoted_expression", "quoted_symbol":
			if depth == 0 {
				return true
			}
		case "syn_quoting_lit", "syntax_quote_lit", "quasiquote", "quasisyntax":
			depth++
		case "unquote", "unquote_splicing", "unquoting_lit", "unquote_splicing_lit", "unsyntax", "unsyntax_splicing":
			if depth > 0 {
				depth--
			}
		case "list", "list_lit", "call":
			head := t.First(p)
			if head <= 0 {
				continue
			}
			switch t.Text(head) {
			case "quote", "substitute", "expression":
				if depth == 0 {
					return true
				}
			case "quasiquote", "quasisyntax":
				depth++
			case "unquote", "unquote-splicing", "unsyntax", "unsyntax-splicing":
				if depth > 0 {
					depth--
				}
			}
		}
	}
	return depth > 0
}

// RecursiveBinding reports a function binding of a labels or letrec form.
func RecursiveBinding(lang string, t Tree, i int) bool {
	bindings := t.Parent(i)
	if bindings <= 0 || !has("list list_lit", t.Kind(i)) {
		return false
	}
	form := t.Parent(bindings)
	if form <= 0 || t.First(form) == 0 || t.Next(t.First(form)) != bindings {
		return false
	}
	return has("labels letrec", Head(lang, t, form)) && t.First(i) != 0 && has("sym_lit symbol", t.Kind(t.First(i)))
}

// computedHead reports a list whose head is a list the language evaluates
// to the procedure it calls: any evaluated list in Clojure and Scheme, and a
// lambda expression in Common Lisp.
func computedHead(lang string, t Tree, i int) bool {
	head := t.First(i)
	if t.Kind(head) != t.Kind(i) || t.First(head) == 0 {
		return false
	}
	if lang == "commonlisp" {
		// The grammar parses a lambda expression as a list holding a defun
		// whose header keyword is lambda.
		form := t.First(head)
		header := t.First(form)
		return t.Kind(form) == "defun" && header != 0 && t.Kind(header) == "defun_header" && t.First(header) != 0 && t.Text(t.First(header)) == "lambda"
	}
	return true
}

// Head is the operator a list form names, spelled as the language
// compares it.
func Head(lang string, t Tree, list int) string {
	if t.First(list) == 0 {
		return ""
	}
	head := t.Text(t.First(list))
	if lang == "commonlisp" {
		head = strings.ToLower(head)
		for _, standard := range []string{"cl:", "common-lisp:"} {
			head = strings.TrimPrefix(head, standard)
		}
	}
	return head
}

type operandSpan struct {
	first, last     int
	elements        bool
	headSyntax      bool
	entryHeadSyntax bool
	entryFormals    bool
	allDescendant   bool
}

// syntaxOperands gives, for each standard form whose bindings, formals or
// clauses are lists but not calls, the operand ranges holding them and how
// deeply nested binding lists stay syntax while initializers and updates
// remain executable. A last operand of 0 extends to every later operand.
var syntaxOperands = map[string]map[string][]operandSpan{
	"scheme":     schemeOperands,
	"commonlisp": commonLispOperands,
}

var commonLispOperands = map[string][]operandSpan{
	"let":                 {{first: 1, last: 1, elements: true}},
	"let*":                {{first: 1, last: 1, elements: true}},
	"symbol-macrolet":     {{first: 1, last: 1, elements: true}},
	"flet":                {{first: 1, last: 1, elements: true, entryFormals: true}},
	"labels":              {{first: 1, last: 1, elements: true, entryFormals: true}},
	"macrolet":            {{first: 1, last: 1, elements: true, entryFormals: true}},
	"do":                  {{first: 1, last: 1, elements: true}, {first: 2, last: 2}},
	"do*":                 {{first: 1, last: 1, elements: true}, {first: 2, last: 2}},
	"dolist":              {{first: 1, last: 1}},
	"dotimes":             {{first: 1, last: 1}},
	"multiple-value-bind": {{first: 1, last: 1}},
	"destructuring-bind":  {{first: 1, last: 1, allDescendant: true}},
	"eval-when":           {{first: 1, last: 1}},
	"cond":                {{first: 1, last: 0}},
	"case":                {{first: 2, last: 0, headSyntax: true}},
	"ccase":               {{first: 2, last: 0, headSyntax: true}},
	"ecase":               {{first: 2, last: 0, headSyntax: true}},
	"typecase":            {{first: 2, last: 0, headSyntax: true}},
	"ctypecase":           {{first: 2, last: 0, headSyntax: true}},
	"etypecase":           {{first: 2, last: 0, headSyntax: true}},
	"declare":             {{first: 1, last: 0, allDescendant: true}},
	"defpackage":          {{first: 1, last: 0, allDescendant: true}},
	"defclass":            {{first: 2, last: 2}, {first: 3, last: 3, elements: true}, {first: 4, last: 0}},
	"define-condition":    {{first: 2, last: 2}, {first: 3, last: 3, elements: true}, {first: 4, last: 0}},
	"defstruct":           {{first: 1, last: 1, allDescendant: true}, {first: 2, last: 0}},
	"deftype":             {{first: 2, last: 2, elements: true}},
	"define-modify-macro": {{first: 2, last: 2, elements: true}},
}

var schemeOperands = map[string][]operandSpan{
	"define":             {{first: 1, last: 1, allDescendant: true}},
	"define-values":      {{first: 1, last: 1, allDescendant: true}},
	"define-record-type": {{first: 2, last: 2}, {first: 4, last: 0}},
	"define-library":     {{first: 1, last: 1, allDescendant: true}},
	"lambda":             {{first: 1, last: 1}},
	"case-lambda":        {{first: 1, last: 0, headSyntax: true}},
	"let":                {{first: 1, last: 1, elements: true}},
	"let*":               {{first: 1, last: 1, elements: true}},
	"letrec":             {{first: 1, last: 1, elements: true}},
	"letrec*":            {{first: 1, last: 1, elements: true}},
	"let-values":         {{first: 1, last: 1, elements: true, entryHeadSyntax: true}},
	"let*-values":        {{first: 1, last: 1, elements: true, entryHeadSyntax: true}},
	"let-syntax":         {{first: 1, last: 1, elements: true}},
	"letrec-syntax":      {{first: 1, last: 1, elements: true}},
	"parameterize":       {{first: 1, last: 1, elements: true}},
	"guard":              {{first: 1, last: 1, elements: true}},
	"do":                 {{first: 1, last: 1, elements: true}, {first: 2, last: 2}},
	"cond":               {{first: 1, last: 0}},
	"case":               {{first: 2, last: 0, headSyntax: true}},
	"syntax-rules":       {{first: 1, last: 0, allDescendant: true}},
	"import":             {{first: 1, last: 0, allDescendant: true}},
	"export":             {{first: 1, last: 0, allDescendant: true}},
	"cond-expand":        {{first: 1, last: 0, headSyntax: true}},
}

// formSyntax reports a list that an enclosing standard form reads as
// syntax rather than evaluating.
func formSyntax(lang string, t Tree, i int) bool {
	if _, ok := syntaxOperand(lang, t, i); ok {
		return true
	}
	if p := t.Parent(i); p > 0 {
		if span, ok := syntaxOperand(lang, t, p); ok && span.elements {
			return true
		}
		// A lambda list and its optional or keyword parameters are syntax.
		// Their default values are evaluated.
		if lambdaList(lang, t, i) || lambdaList(lang, t, p) {
			return true
		}
	}
	for cur, a := i, t.Parent(i); a > 0; cur, a = a, t.Parent(a) {
		if span, ok := syntaxOperand(lang, t, a); ok {
			if span.allDescendant || span.headSyntax && t.First(a) == cur {
				return true
			}
		}
		if gp := t.Parent(a); gp > 0 {
			if span, ok := syntaxOperand(lang, t, gp); ok && span.entryHeadSyntax && t.First(a) == cur {
				return true
			}
		}
	}
	return false
}

// syntaxOperand reports whether i is an operand its enclosing standard form
// reads as syntax, along with that operand's nesting rule. A named let's
// bindings follow its name.
func syntaxOperand(lang string, t Tree, i int) (operandSpan, bool) {
	p := t.Parent(i)
	if p <= 0 || t.First(p) == 0 || t.First(p) == i {
		return operandSpan{}, false
	}
	head := t.First(p)
	spans, ok := syntaxOperands[lang][Head(lang, t, p)]
	if !ok {
		return operandSpan{}, false
	}
	k := 0
	for c := t.Next(head); c != 0; c = t.Next(c) {
		k++
		if c == i {
			break
		}
	}
	if operand := t.Next(head); lang == "scheme" && t.Text(head) == "let" && t.Kind(operand) == "symbol" {
		k--
	}
	for _, span := range spans {
		if k >= span.first && (span.last == 0 || k <= span.last) {
			return span, true
		}
	}
	return operandSpan{}, false
}

// lambdaList reports the parameter list of a Common Lisp definition or of a
// local function binding.
func lambdaList(lang string, t Tree, i int) bool {
	p := t.Parent(i)
	if lang != "commonlisp" || p <= 0 {
		return false
	}
	if t.Kind(p) == "defun_header" {
		return true
	}
	if t.First(p) == 0 || t.Next(t.First(p)) != i {
		return false
	}
	span, ok := syntaxOperand(lang, t, t.Parent(p))
	return ok && span.entryFormals
}
