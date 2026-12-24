package shell

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
)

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
	fields := strings.Fields(line)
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
		return dotAction{cmd: cmd, nullValue: strings.Trim(fields[1], "\"'")}, true, nil
	case ".separator":
		return dotAction{cmd: cmd, separator: strings.Trim(fields[1], "\"'")}, true, nil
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
	if len(toks) != 5 || toks[2] != "set" || !strings.ContainsAny(toks[3][:1], ":@$") {
		return dotAction{cmd: ".parameter"}, errors.New("expected a named literal parameter")
	}
	value := toks[4]
	var literal any
	switch {
	case len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'':
		literal = strings.ReplaceAll(value[1:len(value)-1], "''", "'")
	case len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"':
		literal = strings.ReplaceAll(value[1:len(value)-1], "\"\"", "\"")
	case strings.EqualFold(value, "NULL"):
		literal = nil
	default:
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return dotAction{cmd: ".parameter"}, errors.New("expected a literal, expressions disabled")
		}
		literal = n
	}
	return dotAction{cmd: ".parameter", paramOp: "set", paramName: toks[3], paramValue: literal}, nil
}
