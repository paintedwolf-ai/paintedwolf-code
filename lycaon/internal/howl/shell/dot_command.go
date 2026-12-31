package shell

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
)

func dotArguments(line string) ([]string, error) {
	var out []string
	for {
		line = strings.TrimLeft(line, " \t\r\n")
		if line == "" {
			return out, nil
		}
		quote := line[0]
		if quote != '\'' && quote != '"' {
			end := strings.IndexAny(line, " \t\r\n")
			if end < 0 {
				end = len(line)
			}
			out, line = append(out, line[:end]), line[end:]
			continue
		}
		end := 1
		for end < len(line) && line[end] != quote {
			if quote == '"' && line[end] == '\\' {
				end++
			}
			end++
		}
		if end >= len(line) {
			return nil, fail(Syntax, "unterminated quote in dot command")
		}
		word := line[1:end]
		if quote == '"' {
			word = unescape(word)
		}
		out, line = append(out, word), line[end+1:]
	}
}

// unescape resolves the escapes the sqlite3 shell knows. Any other escaped
// character stands for itself.
func unescape(word string) string {
	known := map[byte]byte{'a': '\a', 'b': '\b', 't': '\t', 'n': '\n', 'v': '\v', 'f': '\f', 'r': '\r'}
	var out []byte
	for i := 0; i < len(word); i++ {
		if word[i] != '\\' || i+1 == len(word) {
			out = append(out, word[i])
			continue
		}
		i++
		if c, ok := known[word[i]]; ok {
			out = append(out, c)
			continue
		}
		value, digits := 0, 0
		for digits < 3 && i+digits < len(word) && word[i+digits] >= '0' && word[i+digits] <= '7' {
			value = value*8 + int(word[i+digits]-'0')
			digits++
		}
		if digits == 0 {
			out = append(out, word[i])
			continue
		}
		out = append(out, byte(value))
		i += digits - 1
	}
	return string(out)
}

type dotAction struct {
	cmd        string
	pattern    string
	mode       string
	nullValue  string
	separator  string
	header     bool
	paramOp    string
	paramName  string
	paramValue any
}

// parseDot reads one dot command line. Preflight and execution share it, so a
// line is admitted or stopped the same way in both.
func parseDot(c *sql.Conn, line string) (dotAction, bool, error) {
	if len(line) > sqlconn.MaxSQL {
		return dotAction{}, false, fail(Unsupported, "oversized dot command")
	}
	fields, err := dotArguments(line)
	if err != nil {
		return dotAction{}, false, err
	}
	if len(fields) == 0 {
		return dotAction{}, false, nil
	}
	cmd := fields[0]
	switch cmd {
	case ".quit":
		return dotAction{cmd: cmd}, true, errQuit
	case ".parameter":
		act, err := parseParameter(c, line)
		return act, true, err
	case ".tables", ".indexes", ".schema":
		if len(fields) > 2 {
			return dotAction{cmd: cmd}, true, errors.New("unexpected metadata arguments")
		}
		pattern := "%"
		if len(fields) > 1 {
			pattern = fields[1]
		}
		return dotAction{cmd: cmd, pattern: pattern}, true, nil
	}
	if len(fields) != 2 {
		return dotAction{cmd: cmd}, true, errors.New("invalid dot arguments")
	}
	switch cmd {
	case ".mode":
		var probe Options
		if err := probe.setMode(fields[1]); err != nil {
			return dotAction{cmd: cmd}, true, err
		}
		return dotAction{cmd: cmd, mode: fields[1]}, true, nil
	case ".nullvalue":
		return dotAction{cmd: cmd, nullValue: fields[1]}, true, nil
	case ".separator":
		return dotAction{cmd: cmd, separator: fields[1]}, true, nil
	case ".headers":
		switch fields[1] {
		case "on", "1":
			return dotAction{cmd: cmd, header: true}, true, nil
		case "off", "0":
			return dotAction{cmd: cmd, header: false}, true, nil
		default:
			return dotAction{cmd: cmd}, true, errors.New("expected on or off")
		}
	default:
		return dotAction{cmd: cmd}, true, fail(Unsupported, "unsupported managed dot command")
	}
}

func parseParameter(c *sql.Conn, line string) (dotAction, error) {
	toks, _, err := sqlconn.Lex(c, line)
	if err != nil {
		return dotAction{cmd: ".parameter"}, err
	}
	if len(toks) == 3 {
		switch toks[2] {
		case "init", "clear":
			return dotAction{cmd: ".parameter", paramOp: toks[2]}, nil
		}
	}
	sign := ""
	if len(toks) == 6 && (toks[4] == "-" || toks[4] == "+") {
		sign, toks = toks[4], append(toks[:4:4], toks[5])
	}
	if len(toks) != 5 || toks[2] != "set" || !strings.ContainsAny(toks[3][:1], ":@$") {
		return dotAction{cmd: ".parameter"}, errors.New("expected a named literal parameter")
	}
	value := toks[4]
	var literal any
	switch {
	case sign != "" || value[0] == '.' || value[0] >= '0' && value[0] <= '9':
		if n, err := strconv.ParseInt(sign+value, 10, 64); err == nil {
			literal = n
		} else if n, err := strconv.ParseFloat(sign+value, 64); err == nil && value[0] <= '9' {
			literal = n
		} else {
			return dotAction{cmd: ".parameter"}, errors.New("expected a literal, expressions disabled")
		}
	case len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'':
		literal = strings.ReplaceAll(value[1:len(value)-1], "''", "'")
	case len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"':
		literal = strings.ReplaceAll(value[1:len(value)-1], "\"\"", "\"")
	case strings.EqualFold(value, "NULL"):
		literal = nil
	default:
		return dotAction{cmd: ".parameter"}, errors.New("expected a literal, expressions disabled")
	}
	return dotAction{cmd: ".parameter", paramOp: "set", paramName: toks[3], paramValue: literal}, nil
}
