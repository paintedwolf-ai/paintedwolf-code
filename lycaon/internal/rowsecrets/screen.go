// Package rowsecrets keeps secret values out of the rows that an agent writes.
package rowsecrets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

// Found names the columns, as relation.column, in which a screening replaced a
// secret value.
type Found struct {
	// References had the value of a managed secret, which its reference replaced.
	References []string
	// Masked had a value that a mask replaced.
	Masked []string
}

// With is the columns of both, each once.
func (f Found) With(other Found) Found {
	return Found{References: union(f.References, other.References), Masked: union(f.Masked, other.Masked)}
}

func union(a, b []string) []string {
	out := slices.Clone(a)
	for _, column := range b {
		if !slices.Contains(out, column) {
			out = append(out, column)
		}
	}
	return out
}

// Screen replaces the secret values in the text that requests carry, by the
// policy of every other stored copy. What a request may carry comes from its
// relation's declaration, so a new relation is covered as it is declared.
func Screen(ctx context.Context, matcher *secretmatch.Matcher, relations []recordrelations.Relation, requests []recordrelations.WriteRequest) (Found, error) {
	var found Found
	if matcher == nil || matcher.Inert() {
		return found, nil
	}
	if relations == nil {
		relations = recordrelations.All()
	}
	ctx = matcher.WithClassifications(ctx, matcher.ClassificationSnapshot(ctx))
	for _, r := range requests {
		at := slices.IndexFunc(relations, func(rel recordrelations.Relation) bool { return rel.Name == r.Relation })
		if at < 0 || relations[at].Write == nil {
			return found, fmt.Errorf("record write names unknown relation %q", r.Relation)
		}
		for _, column := range r.Columns {
			spec, value := relations[at].Write.Columns[column], r.Values[column]
			if value == nil || !spec.KeepsText() {
				continue
			}
			s := &screen{ctx: ctx, matcher: matcher}
			r.Values[column] = s.column(column, value, spec.Shape == recordrelations.ShapeJSON)
			found = found.With(s.found(string(r.Relation) + "." + column))
		}
	}
	return found, nil
}

// screen is the pass over one column.
type screen struct {
	ctx                context.Context
	matcher            *secretmatch.Matcher
	references, masked bool
}

func (s *screen) found(column string) Found {
	var found Found
	if s.references {
		found.References = []string{column}
	}
	if s.masked {
		found.Masked = []string{column}
	}
	return found
}

func (s *screen) column(label string, value any, isJSON bool) any {
	switch v := value.(type) {
	case string:
		if isJSON {
			if out, ok := s.document(label, v); ok {
				return out
			}
		}
		return s.text(label, v)
	case []byte:
		if out := s.text(label, string(v)); out != string(v) {
			return []byte(out)
		}
	case int64:
		return s.number(label, strconv.FormatInt(v, 10), v)
	case float64:
		return s.number(label, strconv.FormatFloat(v, 'f', -1, 64), v)
	}
	return value
}

func (s *screen) text(label, value string) string {
	out, replacements := s.matcher.ProjectLabeledWhere(s.ctx, label, value, nil)
	for _, r := range replacements {
		s.references = s.references || r.Reference != ""
		s.masked = s.masked || r.Reference == ""
	}
	return out
}

// number screens the digits of a number. A replaced number becomes a text.
func (s *screen) number(label, digits string, value any) any {
	if out := s.text(label, digits); out != digits {
		return out
	}
	return value
}

// document screens the keys and values of a JSON text and keeps its shape. It
// reports false for a text that is not one JSON value.
func (s *screen) document(label, text string) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader([]byte(text)))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return "", false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", false
	}
	value = s.node(label, value)
	if !s.references && !s.masked {
		return text, true
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return "", false
	}
	return string(bytes.TrimSuffix(out.Bytes(), []byte("\n"))), true
}

func (s *screen) node(label string, value any) any {
	switch v := value.(type) {
	case string:
		return s.text(label, v)
	case json.Number:
		return s.number(label, v.String(), v)
	case []any:
		for i := range v {
			v[i] = s.node(label, v[i])
		}
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			key = s.text("", key)
			out[key] = s.node(key, item)
		}
		return out
	}
	return value
}
