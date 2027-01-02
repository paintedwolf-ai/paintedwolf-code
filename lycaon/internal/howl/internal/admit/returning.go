package admit

import (
	"slices"
	"strings"
)

// Returning is an INSERT taken apart from its RETURNING list.
type Returning struct {
	Insert       string
	list, target string
	// inserts counts the statement's parameters up to the list. reads has the
	// numbers in the statement of the list's parameters, in the list's order.
	inserts int
	reads   []int
}

// SplitReturning takes the RETURNING list off an INSERT.
func SplitReturning(tokens []string) (Returning, bool) {
	into, at, depth := -1, -1, 0
	for i, token := range tokens {
		switch Fold(token) {
		case "(":
			depth++
		case ")":
			depth--
		case "into":
			if depth == 0 && into < 0 {
				into = i
			}
		case "returning":
			if depth == 0 && into >= 0 {
				at = i
			}
		}
	}
	if at < 0 {
		return Returning{}, false
	}
	end := into + 2
	if tokens[into+2] == "." {
		end += 2
	}
	r := Returning{
		Insert: strings.Join(tokens[:at], " "),
		list:   strings.TrimSuffix(strings.Join(tokens[at+1:], " "), ";"),
		target: strings.Join(tokens[into+1:end], " "),
	}
	var statement parameters
	for _, token := range tokens[:at] {
		statement.number(token)
	}
	r.inserts = len(statement)
	for _, token := range tokens[at+1:] {
		if n, ok := statement.number(token); ok && !slices.Contains(r.reads, n) {
			r.reads = append(r.reads, n)
		}
	}
	return r, true
}

// Read is the query for the RETURNING list over the rows that rowids name. The
// list knows the table by its name, not by an alias of the INSERT.
func (r Returning) Read(rowids []string) string {
	return "SELECT " + r.list + " FROM " + r.target + " WHERE rowid IN (" + strings.Join(rowids, ", ") + ") ORDER BY rowid"
}

// Arguments divides the statement's arguments between Insert and Read.
func (r Returning) Arguments(all []any) (insert, read []any) {
	read = make([]any, len(r.reads))
	for i, n := range r.reads {
		read[i] = all[n]
	}
	return all[:r.inserts], read
}

// parameters are the names of a statement's parameters in SQLite's order: each
// "?" is another one, and a name is one wherever it stands. Compile admits no
// numbered parameters.
type parameters []string

// number returns the parameter's place, or false if the token is none.
func (p *parameters) number(token string) (int, bool) {
	if token == "" || !strings.ContainsRune("?:@$", rune(token[0])) {
		return 0, false
	}
	if at := slices.Index(*p, token); at >= 0 && token != "?" {
		return at, true
	}
	*p = append(*p, token)
	return len(*p) - 1, true
}
