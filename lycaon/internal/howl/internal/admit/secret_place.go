package admit

import (
	"slices"
	"strings"
)

// PlacesInRows reports that every token for which holds is true is a text that
// an INSERT or UPDATE puts into a row as it is: alone, joined to other text by
// ||, or as a value of a JSON text. Anywhere else SQLite would compute with it.
func PlacesInRows(tokens []string, holds func(token string) bool) bool {
	total := 0
	for _, token := range tokens {
		if holds(token) {
			total++
		}
	}
	p := placement{holds: holds}
	return total == p.statement(tokens)
}

// placement counts the held texts that stand where a row takes them unchanged.
type placement struct{ holds func(token string) bool }

func (p placement) statement(tokens []string) int {
	if n := len(tokens); n > 0 && tokens[n-1] == ";" {
		tokens = tokens[:n-1]
	}
	if len(tokens) == 0 {
		return 0
	}
	switch Fold(tokens[0]) {
	case "insert":
		if at := outer(tokens, "values"); at >= 0 {
			return p.tuples(tokens[at+1:])
		}
		if at := outer(tokens, "select"); at >= 0 {
			return p.selected(tokens[at+1:])
		}
	case "update":
		at := outer(tokens, "set")
		if at < 0 {
			return 0
		}
		placed := 0
		for _, item := range items(until(tokens[at+1:], "from", "where", "returning", "order", "limit")) {
			if len(item) > 2 && item[1] == "=" {
				placed += p.expression(item[2:])
			}
		}
		return placed
	}
	return 0
}

// tuples counts in the rows of a VALUES list, which ends at any other word.
func (p placement) tuples(tokens []string) int {
	placed := 0
	for len(tokens) > 0 && tokens[0] == "(" {
		end := closing(tokens)
		if end < 0 {
			return placed
		}
		for _, item := range items(tokens[1:end]) {
			placed += p.expression(item)
		}
		tokens = tokens[end+1:]
		if len(tokens) > 0 && tokens[0] == "," {
			tokens = tokens[1:]
		}
	}
	return placed
}

// selected counts in the result columns of a SELECT that does not compare its
// rows with each other.
func (p placement) selected(tokens []string) int {
	for _, word := range []string{"distinct", "union", "except", "intersect", "group", "having", "order"} {
		if outer(tokens, word) >= 0 {
			return 0
		}
	}
	placed := 0
	for _, item := range items(until(tokens, "from", "where", "limit", "returning", "window")) {
		if n := len(item); n > 2 && Fold(item[n-2]) == "as" {
			item = item[:n-2]
		}
		placed += p.expression(item)
	}
	return placed
}

// expression counts in one value. An operator other than || makes it an answer
// about its parts, so none of them is placed.
func (p placement) expression(tokens []string) int {
	placed := 0
	for _, part := range split(tokens, "||") {
		held := slices.ContainsFunc(part, p.holds)
		switch {
		case !held:
			if !operand(part) {
				return 0
			}
		case len(part) == 1 && strings.HasPrefix(part[0], "'"):
			placed++
		case part[0] == "(" && closing(part) == len(part)-1:
			placed += p.expression(part[1 : len(part)-1])
		case len(part) > 2 && keepsText[Fold(part[0])] && part[1] == "(" && closing(part[1:]) == len(part)-2:
			for _, item := range items(part[2 : len(part)-1]) {
				placed += p.expression(item)
			}
		default:
			return 0
		}
	}
	return placed
}

// keepsText are the functions whose JSON text holds their text arguments whole.
var keepsText = map[string]bool{"json": true, "json_array": true, "json_object": true}

// operand reports one literal, one name, one call or one group in parentheses.
func operand(tokens []string) bool {
	for len(tokens) > 2 && tokens[1] == "." {
		tokens = tokens[2:]
	}
	switch {
	case len(tokens) == 0:
		return false
	case len(tokens) == 1:
		return tokens[0] != "*"
	case tokens[0] == "(":
		return closing(tokens) == len(tokens)-1
	}
	return tokens[1] == "(" && closing(tokens[1:]) == len(tokens)-2
}

// outer finds word outside all parentheses, or returns -1.
func outer(tokens []string, word string) int {
	depth := 0
	for i, token := range tokens {
		switch {
		case token == "(":
			depth++
		case token == ")":
			depth--
		case depth == 0 && Fold(token) == word:
			return i
		}
	}
	return -1
}

func until(tokens []string, words ...string) []string {
	end := len(tokens)
	for _, word := range words {
		if at := outer(tokens, word); at >= 0 {
			end = min(end, at)
		}
	}
	return tokens[:end]
}

// closing finds the parenthesis that ends the one tokens begin with.
func closing(tokens []string) int {
	depth := 0
	for i, token := range tokens {
		switch token {
		case "(":
			depth++
		case ")":
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return -1
}

func items(tokens []string) [][]string { return split(tokens, ",") }

// split cuts tokens at each separator outside all parentheses.
func split(tokens []string, separator string) [][]string {
	var out [][]string
	for {
		at := outer(tokens, separator)
		if at < 0 {
			return append(out, tokens)
		}
		out, tokens = append(out, tokens[:at]), tokens[at+1:]
	}
}
