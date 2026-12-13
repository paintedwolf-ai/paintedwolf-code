package query

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
	nativejq "github.com/lycaon/lycaon/internal/tools/native/jq"
	"github.com/mikefarah/yq/v4/pkg/yqlib"
)

// isSameFormatPreservingEdit reports whether an ordinary nonsecret yq -i
// invocation targets a single JSON, YAML, or TOML document without explicit
// format conversion or reformatting flags.
func (r *yqRun) isSameFormatPreservingEdit() (explicitInput string, ok bool) {
	if r.all || len(r.files) != 1 {
		return "", false
	}
	if r.inv.flag("-P") || r.inv.flag("-I") || r.inv.flag("-N") || r.inv.flag("-0") {
		return "", false
	}
	rawIn := yqOption(r.inv, "-p", "auto")
	rawOut := yqOption(r.inv, "-o", "auto")
	inAuto := rawIn == "" || rawIn == "auto" || rawIn == "a"
	outAuto := rawOut == "" || rawOut == "auto" || rawOut == "a"
	if !inAuto {
		explicitInput = normalizeStructuredFormat(rawIn)
		if explicitInput == "" {
			return "", false
		}
	}
	resolvedIn := normalizeStructuredFormat(r.input)
	if resolvedIn == "" {
		return "", false
	}
	if r.inv.flag("-j") {
		return explicitInput, resolvedIn == "json"
	}
	if !outAuto {
		resolvedOut := normalizeStructuredFormat(rawOut)
		if resolvedOut == "" || resolvedOut != resolvedIn {
			// Explicit format conversion (e.g. -o json on YAML) keeps existing semantics.
			return "", false
		}
	}
	return explicitInput, true
}

func normalizeStructuredFormat(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "json":
		return "json"
	case "yaml", "yml":
		return "yaml"
	case "toml":
		return "toml"
	default:
		return ""
	}
}

// inPlacePreserving runs jq-edit's loss checks and target-format encoders on
// same-format JSON, YAML, and TOML in-place yq edits before replacing the file.
func (r *yqRun) inPlacePreserving(displayPath string, src *source, destination toolcontract.ExecutionRevision, explicitInput string) error {
	doc, err := nativejq.OpenPreservingDocument(displayPath, explicitInput, src.text)
	if err != nil {
		return err
	}
	buf, err := r.inv.owners.Revisions.NewBufferedBytes(r.inv.ctx, r.inv.owners.limit("whole_file_bytes"), "whole_file_bytes")
	if err != nil {
		return err
	}
	defer buf.Close()

	// Evaluate the yq expression into JSON so number literals and structure
	// pass faithfully into the format-preserving encoder.
	encoder := yqlib.NewJSONEncoder(yqlib.JsonPreferences{Indent: 0, UnwrapScalar: false})
	printer := yqlib.NewPrinter(encoder, yqlib.NewSinglePrinterWriter(buf))
	if err := r.evaluate(printer); err != nil {
		return r.fail(err)
	}
	values, err := decodePreservingJSONValues(buf.Bytes)
	if err != nil {
		return r.fail(err)
	}
	encoded, err := doc.Encode(r.expression, values)
	if err != nil {
		return err
	}
	if encoded == src.text {
		return nil
	}
	work := &queryWorking{inv: r.inv}
	defer work.Close()
	if err := work.resize(int64(len(encoded))); err != nil {
		return err
	}
	return r.inv.publishText(src, destination, encoded, work)
}

func decodePreservingJSONValues(data []byte) ([]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var values []any
	for {
		var v any
		if err := dec.Decode(&v); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		values = append(values, v)
	}
	return values, nil
}
