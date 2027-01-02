package commandprogram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// readBuiltin reads one record from the frame's input stream, splits it using
// the reached command's IFS, and assigns the target variables.
func (f *frame) readBuiltin(ctx context.Context, s commandsurface.Statement, fields Fields) error {
	spec, ok, err := ResolveCommand(fields)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("read command is missing from the language catalog")
	}
	bound, err := f.e.ports.Binder.Bind(spec, fields)
	if err != nil {
		var argv *ArgvError
		if errors.As(err, &argv) {
			if gap := f.nativeGap(ctx, spec, argv, fields, nil); gap != nil {
				return f.dispatch(ctx, s, fields, nil)
			}
			f.hostRefusal(ctx, spec.Name, argv.Word, argv.Expected, argv.Code)
			refusal := f.refuse(s.SyntaxLocation, argv.Code, argv.Expected, err)
			refusal.Command, refusal.Option, refusal.Form = spec.Name, argv.Word, spec.Argv
			return refusal
		}
		return err
	}
	reader := newRecordReader(bound, f.io.streams.Input, f.e.limits["record_bytes"])
	operands := bound.Operands()
	names := []string{"REPLY"}
	hasTargets := len(operands) > 0
	if hasTargets {
		names = make([]string, len(operands))
		for i, op := range operands {
			if !VariableName(op.Value) {
				f.hostRefusal(ctx, "read", op.Value, "a valid variable name", policycode.CommandOperandInvalid)
				refusal := f.refuse(s.SyntaxLocation, policycode.CommandOperandInvalid, "a valid variable name", nil)
				refusal.Command, refusal.Option, refusal.Form = "read", op.Value, spec.Argv
				return refusal
			}
			names[i] = op.Value
		}
	}
	duration, timed, valid := readTimeoutDuration(bound)
	return f.inProcess(ctx, s, "read", func(ctx context.Context, _ toolcontract.OperationInvocation) (toolcontract.ProducerResult, error) {
		if !valid {
			option, _ := bound.Last("-t")
			if _, err := fmt.Fprintf(f.io.streams.Error, "read: %s: invalid timeout specification\n", option.Values[0].Value); err != nil {
				return ownerResult(err), err
			}
			return ordinaryResult(1), nil
		}
		if timed && duration == 0 {
			if inputReady(f.io.streams.Input) {
				return ordinaryResult(0), nil
			}
			return ordinaryResult(1), nil
		}
		var record inputRecord
		var readErr error
		if timed && !IsNullInput(reader.input) {
			option, _ := bound.Last("-t")
			record, readErr = reader.readWithin(ctx, duration, f.parent.SourceUnitID, option.Values, fields, f.e.clock(), f.wait)
		} else {
			record, readErr = reader.read(ctx)
		}
		if readErr != nil {
			return ownerResult(readErr), readErr
		}
		_, delimited := bound.Last("-d")
		if HoldsSecretMark(string(record.text)) && (!reader.raw || delimited || len(names) > 1) {
			opaqueErr := opaqueSecretError(s.Span, "", "read")
			return ownerResult(opaqueErr), f.expansionRefusal(ctx, s.SyntaxLocation, opaqueErr)
		}
		ifs, set := f.scope().Variable("IFS")
		if !set {
			ifs = defaultIFS
		}
		values := splitReadFields(record.text, record.escaped, len(names), !hasTargets && reader.raw, ifs)
		f.state.vars.takes(streamOrigins(f.io.streams.Input))
		for i, name := range names {
			if err := f.state.vars.Assign(ctx, name, values[i]); err != nil {
				return ownerResult(err), f.expansionRefusal(ctx, s.SyntaxLocation, err)
			}
		}
		res := ordinaryResult(record.status())
		if record.status() == 1 {
			res.PublicationEligible = true
			res.PublicationBasis = toolcontract.NativeComparisonPublication
		}
		return res, nil
	})
}

// recordReader takes one delimited record from a stream. Unless raw, a
// backslash keeps the byte after it literal and joins lines.
type recordReader struct {
	input     io.Reader
	limit     int64
	delimiter byte
	raw       bool
}

func newRecordReader(bound BoundArgv, input io.Reader, limit int64) recordReader {
	_, raw := bound.Last("-r")
	delim := byte('\n')
	if opt, ok := bound.Last("-d"); ok {
		if len(opt.Values) > 0 && len(opt.Values[0].Value) > 0 {
			delim = opt.Values[0].Value[0]
		} else {
			delim = 0
		}
	}
	return recordReader{input: input, limit: limit, delimiter: delim, raw: raw}
}

// inputRecord is a record's bytes, which of them were escaped, and whether its
// delimiter came before the input or the time ended.
type inputRecord struct {
	text     []byte
	escaped  []bool
	complete bool
	timedOut bool
}

func (r inputRecord) status() int {
	if r.timedOut {
		return 142
	}
	if !r.complete {
		return 1
	}
	return 0
}

func (r recordReader) read(ctx context.Context) (inputRecord, error) {
	var record inputRecord
	if r.input == nil {
		return record, nil
	}
	add := func(c byte, escaped bool) error {
		record.text, record.escaped = append(record.text, c), append(record.escaped, escaped)
		if size := int64(len(record.text)); size > r.limit {
			return &StreamLimitError{Limit: "record_bytes", Maximum: r.limit, Observed: size}
		}
		return nil
	}
	var b [1]byte
	for {
		if err := ctx.Err(); err != nil {
			return record, err
		}
		n, err := readContext(ctx, r.input, b[:])
		if n > 0 {
			escaped := !r.raw && b[0] == '\\'
			if escaped {
				if n, err = readContext(ctx, r.input, b[:]); n == 0 {
					b[0], escaped = '\\', false
				} else if b[0] == '\n' {
					continue
				}
			} else if b[0] == r.delimiter {
				record.complete = true
				return record, nil
			}
			if limitErr := add(b[0], escaped); limitErr != nil {
				return inputRecord{}, limitErr
			}
		}
		if errors.Is(err, io.EOF) {
			return record, nil
		}
		if err != nil {
			return record, err
		}
	}
}

func isIFSByte(c byte, ifs string) bool {
	return strings.IndexByte(ifs, c) >= 0
}

func splitReadFields(record []byte, escaped []bool, count int, preserveAll bool, ifs string) []string {
	out := make([]string, count)
	if count == 0 {
		return out
	}
	if preserveAll || ifs == "" {
		out[0] = string(record)
		return out
	}
	i, end := 0, len(record)
	for i < end && !escaped[i] && isIFSByte(record[i], ifs) && isIFSWhitespace(record[i]) {
		i++
	}
	for end > i && !escaped[end-1] && isIFSByte(record[end-1], ifs) && isIFSWhitespace(record[end-1]) {
		end--
	}
	for field := range count {
		if field == count-1 {
			out[field] = string(record[i:end])
			break
		}
		start := i
		for i < end && (escaped[i] || !isIFSByte(record[i], ifs)) {
			i++
		}
		out[field] = string(record[start:i])
		if i >= end {
			break
		}
		if isIFSWhitespace(record[i]) {
			for i < end && !escaped[i] && isIFSByte(record[i], ifs) && isIFSWhitespace(record[i]) {
				i++
			}
			if i < end && !escaped[i] && isIFSByte(record[i], ifs) && !isIFSWhitespace(record[i]) {
				i++
			}
		} else {
			i++
		}
		for i < end && !escaped[i] && isIFSByte(record[i], ifs) && isIFSWhitespace(record[i]) {
			i++
		}
	}
	return out
}

func isIFSWhitespace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' }
