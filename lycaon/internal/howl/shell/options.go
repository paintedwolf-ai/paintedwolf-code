package shell

import (
	"errors"
	"fmt"
	"strings"
)

// Options is the single operand decoder for the command dispatcher and shell.
type Options struct {
	Operand    string
	ReadOnly   bool
	Statements []string
	format
}
type format struct {
	mode      string
	headers   headerRule
	sep, null string
}

// headerRule says when list, csv and column output has a header.
type headerRule int

const (
	// headersByMode is the start: only column output has one.
	headersByMode headerRule = iota
	headersNever
	headersAlways
	// headersWithRows is what .headers on asks for: none above an empty result.
	headersWithRows
)

func (f format) header() bool {
	return f.headers == headersAlways || f.headers == headersWithRows || f.headers == headersByMode && f.mode == "column"
}

// headerAlone reports that an empty result has its header too.
func (f format) headerAlone() bool { return f.header() && f.headers != headersWithRows }

func Parse(args []string) (Options, error) {
	opts := Options{format: format{mode: "list", sep: "|"}}
	var unsupported error
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") {
			args = append([]string{arg}, args...)
			break
		}
		flag := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
		switch flag {
		case "batch", "bail":
		case "readonly":
			opts.ReadOnly = true
		case "header":
			opts.headers = headersAlways
		case "noheader":
			opts.headers = headersNever
		case "separator", "nullvalue":
			if len(args) == 0 {
				return opts, fmt.Errorf("missing operand for %s", arg)
			}
			if flag == "separator" {
				opts.sep = args[0]
			} else {
				opts.null = args[0]
			}
			args = args[1:]
		default:
			if err := opts.setMode(flag); err != nil {
				unsupported = errors.New("unsupported managed sqlite3 option")
			}
		}
	}
	if len(args) == 0 || args[0] == "" {
		return opts, errors.New("missing database operand")
	}
	opts.Operand = args[0]
	opts.Statements = args[1:]
	return opts, unsupported
}
func (f *format) setMode(mode string) error {
	switch mode {
	case "list", "csv", "json", "line", "column":
	default:
		return errors.New("unsupported SQLite mode")
	}
	f.mode = mode
	f.sep, f.null = "|", ""
	if mode == "csv" {
		f.sep = ","
	}
	return nil
}
