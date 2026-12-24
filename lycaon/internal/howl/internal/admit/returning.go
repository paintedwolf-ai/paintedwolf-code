package admit

import "strings"

// Returning is an INSERT taken apart from its RETURNING list.
type Returning struct {
	Insert string
	list   string
	target string
	// Anonymous counts the "?" parameters of Insert.
	Anonymous int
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
	for _, token := range tokens[:at] {
		if token == "?" {
			r.Anonymous++
		}
	}
	return r, true
}

// Read is the query for the RETURNING list over the rows that rowids name. The
// list knows the table by its name, not by an alias of the INSERT.
func (r Returning) Read(rowids []string) string {
	return "SELECT " + r.list + " FROM " + r.target + " WHERE rowid IN (" + strings.Join(rowids, ", ") + ") ORDER BY rowid"
}
