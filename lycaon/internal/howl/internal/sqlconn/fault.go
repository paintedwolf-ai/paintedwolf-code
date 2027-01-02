package sqlconn

import (
	"database/sql"
	"errors"
	"strings"

	"modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"
)

// FaultKind says at what SQLite stopped in a statement that it does not compile.
type FaultKind int

const (
	// FaultNone is a statement that reads well and has no place for its error.
	FaultNone FaultKind = iota
	// FaultEnd is a statement that ends before it is complete.
	FaultEnd
	// FaultQuote is quoted text that never closes.
	FaultQuote
	// FaultToken is a word or sign that cannot stand where it does.
	FaultToken
	// FaultUse is a statement that reads well, with a part that SQLite refuses.
	FaultUse
)

// Fault is the place of an error. Token is empty at the end of the statement.
type Fault struct {
	Kind   FaultKind
	Offset int
	Token  string
	// Open is the byte of the last bracket that the statement leaves open, or -1.
	Open int
}

// An illegal sign ends every parse at itself, before SQLite looks up a name.
const illegalSign = "\n\x01"

// FindFault locates the error of a statement that did not compile. It only
// prepares, never runs, and reads the place from SQLite instead of its message.
func FindFault(c *sql.Conn, text string) (found Fault, err error) {
	err = Access(c, func(raw Control) error {
		found = findFault(raw, text)
		return nil
	})
	return found, err
}

func findFault(raw Control, text string) Fault {
	at := errorOffset(raw, text)
	if at < 0 || at >= len(text) {
		// A sign for the end is refused only where the statement needs more.
		if end := text + "\n;"; errorOffset(raw, end) == len(end)-1 {
			return Fault{Kind: FaultEnd, Offset: len(strings.TrimRight(text, " \t\n\f\r")), Open: openBracket(raw, text)}
		}
		return Fault{Open: -1}
	}
	tokens, _, err := raw.Lex(text[at:])
	if err != nil || len(tokens) == 0 {
		return Fault{Open: -1}
	}
	fault := Fault{Kind: FaultUse, Offset: at, Token: tokens[0], Open: -1}
	switch {
	case fault.Token == ";":
		fault.Kind, fault.Token, fault.Open = FaultEnd, "", openBracket(raw, text[:at])
	case unclosed(fault.Token):
		fault.Kind = FaultQuote
	case errorOffset(raw, text[:at+len(fault.Token)]+illegalSign) == at && !unknownDatabase(raw, text, at, tokens):
		fault.Kind = FaultToken
	}
	return fault
}

// unknownDatabase reports that the word at a byte stands before a dot and would
// be accepted if it named the main database. SQLite looks up that name while it
// still reads the statement.
func unknownDatabase(raw Control, text string, at int, tokens []string) bool {
	if len(tokens) < 2 || tokens[1] != "." {
		return false
	}
	// Some pragmas act while they are prepared, so nothing is allowed here.
	refuse := func(sqlite.AuthorizerActionCode, string, string, string, string) sqlite.AuthorizerReturnCode {
		return sqlite.AuthorizerDeny
	}
	if raw.RegisterAuthorizer(refuse) != nil {
		return false
	}
	reads := errorOffset(raw, text[:at]+"main"+text[at+len(tokens[0]):]) != at
	return raw.RegisterAuthorizer(nil) == nil && reads
}

// unresolvedName is refused with its place once SQLite has found the tables of a
// query, and before it asks a table for a plan.
const unresolvedName = "no_table_has.this_column"

// LacksTable reports that SQLite does not find a table, or one that it reads.
func LacksTable(c *sql.Conn, table string) (lacks bool, err error) {
	err = Access(c, func(raw Control) error {
		_, _, _, _, failed := raw.Inspect("SELECT " + unresolvedName + " FROM " + table)
		found, ok := errors.AsType[*sqlite.Error](failed)
		lacks = ok && found.Code() == lib.SQLITE_ERROR && raw.ErrorOffset() < 0
		return nil
	})
	return lacks, err
}

// LacksColumn reports that a table which SQLite finds does not have all of columns.
func LacksColumn(c *sql.Conn, table string, columns ...string) (lacks bool, err error) {
	err = Access(c, func(raw Control) error {
		named := "SELECT "
		for _, column := range columns {
			named += "written." + column + ", "
		}
		at := errorOffset(raw, named+unresolvedName+" FROM "+table+" AS written")
		lacks = at >= 0 && at < len(named)
		return nil
	})
	return lacks, err
}

func errorOffset(raw Control, text string) int {
	if _, _, _, _, err := raw.Inspect(text); err == nil {
		return -1
	}
	return raw.ErrorOffset()
}

// unclosed reports that a token starts with a quotation mark and has no end.
func unclosed(token string) bool {
	switch mark := token[:1]; mark {
	case "'", `"`, "`":
		return strings.Count(token, mark)%2 == 1
	case "[":
		return !strings.HasSuffix(token, "]")
	}
	return false
}

// openBracket returns the byte of the last bracket in text that never closes.
func openBracket(raw Control, text string) int {
	tokens, _, err := raw.Lex(text)
	if err != nil {
		return -1
	}
	var open []int
	at := 0
	for _, token := range tokens {
		at = tokenStart(text, at, token)
		switch {
		case token == "(":
			open = append(open, at)
		case token == ")" && len(open) > 0:
			open = open[:len(open)-1]
		}
		at += len(token)
	}
	if len(open) == 0 {
		return -1
	}
	return open[len(open)-1]
}

// tokenStart skips the spaces and comments before the token that follows at.
func tokenStart(text string, at int, token string) int {
	for at < len(text) {
		rest := text[at:]
		switch {
		case strings.HasPrefix(rest, "--"):
			end := strings.IndexByte(rest, '\n')
			if end < 0 {
				return at
			}
			at += end + 1
		case strings.HasPrefix(rest, "/*"):
			end := strings.Index(rest[2:], "*/")
			if end < 0 {
				return at
			}
			at += end + 4
		case strings.HasPrefix(rest, token):
			return at
		default:
			at++
		}
	}
	return at
}
