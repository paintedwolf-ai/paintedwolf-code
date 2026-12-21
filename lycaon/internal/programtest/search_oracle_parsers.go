package programtest

import "strings"

// fzfRequiredArgFlags lists fzf options that always consume the next argv token
// when not written with `=value`.
var fzfRequiredArgFlags = map[string]bool{
	"-f": true, "--filter": true, "-q": true, "--query": true,
	"-d": true, "--delimiter": true, "-n": true, "--nth": true,
	"--accept-nth": true, "--algo": true, "--bind": true,
	"--border-label": true, "--border-label-pos": true,
	"--ellipsis": true, "--expect": true, "--footer": true,
	"--footer-label": true, "--footer-label-pos": true,
	"--ghost": true, "--gutter": true, "--gutter-raw": true,
	"--header": true, "--header-label": true, "--header-label-pos": true,
	"--header-lines": true, "--height": true, "--history": true,
	"--history-size": true, "--hscroll-off": true, "--id-nth": true,
	"--info": true, "--info-command": true, "--input-label": true,
	"--input-label-pos": true, "--jump-labels": true, "--layout": true,
	"--list-label": true, "--list-label-pos": true, "--margin": true,
	"--marker": true, "--marker-multi-line": true, "--min-height": true,
	"--padding": true, "--pointer": true, "--preview": true,
	"--preview-label": true, "--preview-label-pos": true,
	"--preview-window": true, "--prompt": true, "--scheme": true,
	"--scroll-off": true, "--tabstop": true, "--tail": true,
	"--tiebreak": true, "--walker": true, "--walker-root": true,
	"--walker-skip": true, "--with-nth": true, "--with-shell": true,
	"--wrap-sign": true,
}

// fzfOptionalArgFlags lists fzf options that consume the next argv token only
// when it does not start with `-`.
var fzfOptionalArgFlags = map[string]bool{
	"-m": true, "--multi": true, "--border": true, "--color": true,
	"--footer-border": true, "--gap": true, "--header-border": true,
	"--header-lines-border": true, "--input-border": true,
	"--list-border": true, "--listen": true, "--listen-unsafe": true,
	"--popup": true, "--scrollbar": true, "--style": true, "--tmux": true,
}

// parseFzfArgv extracts option names in option position and `--bind` values,
// skipping option values and stopping at `--`.
func parseFzfArgv(argv []string) (map[string]struct{}, []string) {
	opts := make(map[string]struct{}, len(argv))
	var binds []string
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "--") {
			name, val, hasEq := strings.Cut(a, "=")
			opts[name] = struct{}{}
			if hasEq {
				if name == "--bind" {
					binds = append(binds, val)
				}
				continue
			}
			if fzfRequiredArgFlags[name] && i+1 < len(argv) {
				i++
				if name == "--bind" {
					binds = append(binds, argv[i])
				}
			} else if fzfOptionalArgFlags[name] && i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "-") {
				i++
			}
			continue
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			for j := 1; j < len(a); j++ {
				flag := "-" + a[j:j+1]
				opts[flag] = struct{}{}
				if fzfRequiredArgFlags[flag] {
					if j+1 < len(a) {
						break
					}
					if i+1 < len(argv) {
						i++
					}
					break
				}
				if fzfOptionalArgFlags[flag] {
					if j+1 < len(a) {
						break
					}
					if i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "-") {
						i++
					}
					break
				}
			}
		}
	}
	return opts, binds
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
// or `--`.
func parseReadtagsArgv(argv []string, arity map[string]int) (map[string]struct{}, map[string][]string) {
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
			opts[name] = struct{}{}
			if hasEq {
				recordExpr(name, val)
				continue
			}
			if arity[name] > 0 && i+1 < len(argv) {
				i++
				recordExpr(name, argv[i])
			}
			continue
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			for j := 1; j < len(a); j++ {
				flag := "-" + a[j:j+1]
				opts[flag] = struct{}{}
				if arity[flag] > 0 {
					if j+1 < len(a) {
						recordExpr(flag, a[j+1:])
						break
					}
					if i+1 < len(argv) {
						i++
						recordExpr(flag, argv[i])
					}
					break
				}
			}
		}
	}
	return opts, exprs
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
