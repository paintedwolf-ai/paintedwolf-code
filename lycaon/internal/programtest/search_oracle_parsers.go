package programtest

import (
	"fmt"
	"strings"
)

// parseFzfArgv extracts option names in option position and `--bind` values
// using the authoritative per-spelling arg_kind table from the pinned fzf
// inventory. Unknown flags, invalid `=value` forms, and missing required
// arguments fail closed.
func parseFzfArgv(argv []string, argKinds map[string]string) (map[string]struct{}, []string, error) {
	opts := make(map[string]struct{}, len(argv))
	var binds []string
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "--") {
			name, val, hasEq := strings.Cut(a, "=")
			kind, ok := argKinds[name]
			if !ok {
				return nil, nil, fmt.Errorf("unknown fzf option %q", name)
			}
			opts[name] = struct{}{}
			if hasEq {
				if kind == "none" {
					return nil, nil, fmt.Errorf("fzf 0-arg option %q does not accept =value", name)
				}
				if name == "--bind" {
					binds = append(binds, val)
				}
				continue
			}
			switch kind {
			case "none":
			case "required":
				if i+1 >= len(argv) {
					return nil, nil, fmt.Errorf("fzf option %q missing required argument", name)
				}
				i++
				if name == "--bind" {
					binds = append(binds, argv[i])
				}
			case "optional":
				if i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "-") && !strings.HasPrefix(argv[i+1], "+") {
					i++
				}
			case "optional_numeric":
				if i+1 < len(argv) && len(argv[i+1]) > 0 && argv[i+1][0] >= '0' && argv[i+1][0] <= '9' {
					i++
				}
			case "dirs":
				if i+1 >= len(argv) {
					return nil, nil, fmt.Errorf("fzf option %q missing directory argument", name)
				}
				i++
				for i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "-") && !strings.HasPrefix(argv[i+1], "+") {
					i++
				}
			default:
				return nil, nil, fmt.Errorf("fzf option %q has unsupported arg_kind %q", name, kind)
			}
			continue
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			for j := 1; j < len(a); j++ {
				flag := "-" + a[j:j+1]
				kind, ok := argKinds[flag]
				if !ok {
					return nil, nil, fmt.Errorf("unknown fzf short option %q in %q", flag, a)
				}
				opts[flag] = struct{}{}
				switch kind {
				case "none":
				case "required":
					if j+1 < len(a) {
						j = len(a)
						break
					}
					if i+1 >= len(argv) {
						return nil, nil, fmt.Errorf("fzf short option %q missing required argument", flag)
					}
					i++
					j = len(a)
				case "optional":
					if j+1 < len(a) {
						j = len(a)
						break
					}
					if i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "-") && !strings.HasPrefix(argv[i+1], "+") {
						i++
					}
					j = len(a)
				case "optional_numeric":
					if j+1 < len(a) {
						j = len(a)
						break
					}
					if i+1 < len(argv) && len(argv[i+1]) > 0 && argv[i+1][0] >= '0' && argv[i+1][0] <= '9' {
						i++
					}
					j = len(a)
				default:
					return nil, nil, fmt.Errorf("fzf short option %q has unsupported arg_kind %q", flag, kind)
				}
			}
			continue
		}
		if strings.HasPrefix(a, "+") && len(a) > 1 {
			return nil, nil, fmt.Errorf("unsupported fzf plus-prefixed option %q", a)
		}
	}
	return opts, binds, nil
}

// parseFzfBindActions parses fzf `--bind` values into action names and whether
// each action was invoked with an argument payload `(...)`.
func parseFzfBindActions(binds []string) map[string]bool {
	actions := make(map[string]bool)
	for _, b := range binds {
		for _, entry := range splitOutsideParens(b, ',') {
			_, spec, ok := strings.Cut(entry, ":")
			if !ok {
				continue
			}
			for _, part := range splitOutsideParens(spec, '+') {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				name, rest, hasParen := strings.Cut(part, "(")
				name = strings.TrimSpace(name)
				if name == "" {
					continue
				}
				hasArg := hasParen && strings.HasSuffix(rest, ")")
				actions[name] = hasArg
			}
		}
	}
	return actions
}

func splitOutsideParens(s string, sep byte) []string {
	var out []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case sep:
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	return append(out, s[start:])
}

// parseReadtagsArgv extracts option names in option position and expression
// values keyed by DSL kind ("filter", "sorter", "formatter"), stopping at `-`
// or `--`. Unknown options, invalid `=value` forms, and missing required
// arguments fail closed.
func parseReadtagsArgv(argv []string, arity map[string]int) (map[string]struct{}, map[string][]string, error) {
	opts := make(map[string]struct{}, len(argv))
	exprs := make(map[string][]string, 3)
	recordExpr := func(opt, val string) {
		switch opt {
		case "-Q", "--filter":
			exprs["filter"] = append(exprs["filter"], val)
		case "-S", "--sorter":
			exprs["sorter"] = append(exprs["sorter"], val)
		case "-F", "--formatter":
			exprs["formatter"] = append(exprs["formatter"], val)
		}
	}
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if a == "-" || a == "--" {
			break
		}
		if strings.HasPrefix(a, "--") {
			name, val, hasEq := strings.Cut(a, "=")
			ar, ok := arity[name]
			if !ok {
				return nil, nil, fmt.Errorf("unknown readtags option %q", name)
			}
			opts[name] = struct{}{}
			if hasEq {
				if ar == 0 {
					return nil, nil, fmt.Errorf("readtags 0-arity option %q does not accept =value", name)
				}
				recordExpr(name, val)
				continue
			}
			if ar > 0 {
				if i+1 >= len(argv) {
					return nil, nil, fmt.Errorf("readtags option %q missing required argument", name)
				}
				i++
				recordExpr(name, argv[i])
			}
			continue
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			for j := 1; j < len(a); j++ {
				flag := "-" + a[j:j+1]
				ar, ok := arity[flag]
				if !ok {
					return nil, nil, fmt.Errorf("unknown readtags short option %q in %q", flag, a)
				}
				opts[flag] = struct{}{}
				if ar > 0 {
					if j+1 < len(a) {
						recordExpr(flag, a[j+1:])
						break
					}
					if i+1 >= len(argv) {
						return nil, nil, fmt.Errorf("readtags short option %q missing required argument", flag)
					}
					i++
					recordExpr(flag, argv[i])
					break
				}
			}
		}
	}
	return opts, exprs, nil
}

type sexprTokenKind int

const (
	sexprParen sexprTokenKind = iota
	sexprString
	sexprRegex
	sexprRegexI
	sexprSymbol
)

type sexprToken struct {
	kind sexprTokenKind
	val  string
}

func lexReadtagsSexpr(s string) []sexprToken {
	var tokens []sexprToken
	for i := 0; i < len(s); {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}
		if c == '(' || c == ')' {
			tokens = append(tokens, sexprToken{kind: sexprParen, val: s[i : i+1]})
			i++
			continue
		}
		if c == '"' {
			i++
			for i < len(s) && s[i] != '"' {
				if s[i] == '\\' && i+1 < len(s) {
					i += 2
				} else {
					i++
				}
			}
			if i < len(s) {
				i++
			}
			tokens = append(tokens, sexprToken{kind: sexprString})
			continue
		}
		if strings.HasPrefix(s[i:], "#/") {
			i += 2
			for i < len(s) {
				if s[i] == '\\' && i+1 < len(s) {
					i += 2
				} else if s[i] == '/' {
					i++
					break
				} else {
					i++
				}
			}
			if i < len(s) && s[i] == 'i' && (i+1 == len(s) || isSexprDelim(s[i+1])) {
				i++
				tokens = append(tokens, sexprToken{kind: sexprRegexI, val: "#/PATTERN/i"})
			} else {
				tokens = append(tokens, sexprToken{kind: sexprRegex, val: "#/PATTERN/"})
			}
			continue
		}
		start := i
		for i < len(s) && !isSexprDelim(s[i]) {
			i++
		}
		tokens = append(tokens, sexprToken{kind: sexprSymbol, val: s[start:i]})
	}
	return tokens
}

func isSexprDelim(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '(' || b == ')' || b == '"'
}

func isReadtagsValueAtom(term string) bool {
	switch term {
	case "true", "false", "#t", "#f", "nil":
		return true
	}
	return len(term) > 1 && (term[0] == '$' || term[0] == '&')
}

func readtagsExprExercisesTerm(expr, term string) bool {
	tokens := lexReadtagsSexpr(expr)
	wantAtom := isReadtagsValueAtom(term)
	for i, tok := range tokens {
		inOpPos := i > 0 && tokens[i-1].kind == sexprParen && tokens[i-1].val == "("
		switch term {
		case "#/PATTERN/":
			if inOpPos && tok.kind == sexprRegex {
				return true
			}
		case "#/PATTERN/i":
			if inOpPos && tok.kind == sexprRegexI {
				return true
			}
		default:
			if tok.kind != sexprSymbol || tok.val != term {
				continue
			}
			if wantAtom || inOpPos {
				return true
			}
		}
	}
	return false
}
