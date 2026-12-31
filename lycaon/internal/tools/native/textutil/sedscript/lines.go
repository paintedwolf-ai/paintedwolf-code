package sedscript

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// SelectLines are the numbers of the lines, of total, that a command with this
// address applies to. The address holds line numbers and $ only; an empty one
// selects every line.
func SelectLines(ctx context.Context, memory *toolcontract.ProgramMemory, address string, total int) (map[int]bool, error) {
	program, err := Parse(ctx, memory, address+"=", false, noRegex{})
	if err != nil {
		return nil, err
	}
	defer program.Close()
	var numbers bytes.Buffer
	machine, err := NewMachine(ctx, program, Config{Quiet: true, Delimiter: '\n', Stdout: &numbers})
	if err != nil {
		return nil, err
	}
	if _, err := machine.Stream(&blankLines{left: total}, nil); err != nil {
		return nil, err
	}
	selected := make(map[int]bool, total)
	for text := range strings.FieldsSeq(numbers.String()) {
		number, err := strconv.Atoi(text)
		if err != nil {
			return nil, err
		}
		selected[number] = true
	}
	return selected, nil
}

type noRegex struct{}

func (noRegex) Compile(context.Context, string, bool, bool) (Regex, error) {
	return nil, errors.New("a line selection has no regular expression")
}

type blankLines struct{ left int }

func (l *blankLines) Next() (Record, error) {
	if l.left == 0 {
		return Record{}, io.EOF
	}
	l.left--
	return Record{Terminated: true}, nil
}
