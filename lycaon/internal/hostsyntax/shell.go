// Package hostsyntax encodes host values into text another program parses:
// POSIX shell words, Python literals, and the placeholder layers ssh and git
// apply before their own shell. Each grammar has one encoder, and its result
// type can only be built here.
package hostsyntax

import (
	"errors"
	"regexp"
	"strings"
)

// Shell is POSIX shell text whose words expand to exactly the values it was
// built from.
type Shell struct{ text string }

func (s Shell) String() string { return s.text }

// plainWord needs no quoting as an argument. "@" stays quoted at the start so
// session addresses are never read as words the product resolves.
var plainWord = regexp.MustCompile(`^[A-Za-z0-9_./:=@%+,-]+$`)

var doubleQuoteReplacer = strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`")

// ShellWord renders one argument word.
func ShellWord(word string) Shell {
	if plainWord.MatchString(word) && !strings.HasPrefix(word, "@") {
		return Shell{word}
	}
	return Shell{singleQuote(word)}
}

// ShellCommand renders a program and its arguments. A bare first word holding
// "=" would be read as an assignment, so it is quoted.
func ShellCommand(words ...string) Shell {
	quoted := make([]string, len(words))
	for i, word := range words {
		quoted[i] = ShellWord(word).text
		if i == 0 && strings.Contains(word, "=") && quoted[i] == word {
			quoted[i] = singleQuote(word)
		}
	}
	return Shell{strings.Join(quoted, " ")}
}

// ShellJoin joins already encoded words with spaces.
func ShellJoin(words ...Shell) Shell {
	parts := make([]string, len(words))
	for i, word := range words {
		parts[i] = word.text
	}
	return Shell{strings.Join(parts, " ")}
}

// ShellVariablePath renders "$name/rel" (or "$name" when rel is empty) as one
// double-quoted word; trailingSlash keeps a final "/".
func ShellVariablePath(name, rel string, trailingSlash bool) Shell {
	suffix := ""
	if trailingSlash {
		suffix = "/"
	}
	if rel == "" {
		return Shell{`"$` + name + suffix + `"`}
	}
	return Shell{`"$` + name + `/` + doubleQuoteReplacer.Replace(rel) + suffix + `"`}
}

// ShellQuotedWord renders one argument word always single-quoted.
func ShellQuotedWord(word string) Shell { return Shell{singleQuote(word)} }

func singleQuote(word string) string {
	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
}

// SSHConfigPaths renders file names as one ssh config value holding a list
// of paths, such as UserKnownHostsFile: each name double-quoted for ssh's own
// word splitting, with its %-tokens escaped. ssh also expands ${NAME} in
// these values and has no escape for it, so a name holding "${" cannot be
// written and is refused.
func SSHConfigPaths(paths ...string) (string, bool) {
	quoted := make([]string, len(paths))
	for i, path := range paths {
		if strings.Contains(path, "${") {
			return "", false
		}
		quoted[i] = `"` + sshConfigReplacer.Replace(path) + `"`
	}
	return strings.Join(quoted, " "), true
}

var sshConfigReplacer = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%")

var placeholder = regexp.MustCompile(`^%[A-Za-z]$`)

// SSHProxyCommand renders a ProxyCommand value: the program words, with ssh's
// %-tokens escaped so ssh hands its shell exactly them, then the tokens
// (such as "%h") ssh is meant to fill.
func SSHProxyCommand(words []string, tokens ...string) string {
	return withPlaceholders(ShellCommand(words...), tokens)
}

// GitFilterCommand renders a filter driver command: the program words, with
// git's %-placeholders escaped, then the placeholders (such as "%f") git is
// meant to fill.
func GitFilterCommand(words []string, placeholders ...string) string {
	return withPlaceholders(ShellCommand(words...), placeholders)
}

func withPlaceholders(command Shell, tokens []string) string {
	out := strings.ReplaceAll(command.text, "%", "%%")
	for _, token := range tokens {
		if !placeholder.MatchString(token) {
			panic("hostsyntax: " + token + " is not a placeholder")
		}
		out += " " + token
	}
	return out
}

// GitQuotedWords renders words in git's sq_quote format, the form bisect
// records in BISECT_NAMES and BISECT_LOG: every word single-quoted, with "'"
// and "!" written outside the quotes as \' and \!.
func GitQuotedWords(words ...string) string {
	quoted := make([]string, len(words))
	for i, word := range words {
		quoted[i] = "'" + gitSQReplacer.Replace(word) + "'"
	}
	return strings.Join(quoted, " ")
}

// ErrRecordNewline reports a word that git's line records cannot hold.
var ErrRecordNewline = errors.New("a word holds a newline, which git's line records cannot hold")

// GitRecordWords renders words for git's line records (BISECT_NAMES and
// BISECT_LOG), which git reads back a line at a time: the sq_quote form, and
// a refusal for any word holding a newline.
func GitRecordWords(words ...string) (string, error) {
	for _, word := range words {
		if strings.Contains(word, "\n") {
			return "", ErrRecordNewline
		}
	}
	return GitQuotedWords(words...), nil
}

var gitSQReplacer = strings.NewReplacer(`'`, `'\''`, `!`, `'\!'`)
