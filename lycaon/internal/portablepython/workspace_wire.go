package portablepython

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

const (
	workspaceRequest  = 128 << 10
	workspaceResponse = 1 << 20
	workspaceTotal    = 16 << 20
)

var (
	errWorkspace      = errors.New("invalid workspace request")
	errWorkspaceLimit = fmt.Errorf("workspace request limit: %w", shell.ErrQuota)
)

type workspaceRowParams struct {
	Values []wireValue          `json:"values"`
	Named  map[string]wireValue `json:"named"`
}

type workspaceRequestFrame struct {
	Action     string               `json:"action"`
	Connection string               `json:"connection"`
	Cursor     string               `json:"cursor"`
	Root       string               `json:"root"`
	SQL        string               `json:"sql"`
	Isolation  string               `json:"isolation"`
	Values     []wireValue          `json:"values"`
	Named      map[string]wireValue `json:"named"`
	Rows       []workspaceRowParams `json:"rows"`
	Count      int                  `json:"count"`
	// Begin asks for CPython's legacy implicit transaction before DML.
	Begin     bool   `json:"begin"`
	Operation string `json:"operation"`
}
type workspaceReply struct {
	Error string `json:"error,omitempty"`
	Code  string `json:"code,omitempty"`
	// ErrorClass picks the guest's exception class.
	ErrorClass    string        `json:"error_class,omitempty"`
	Connection    string        `json:"connection,omitempty"`
	Cursor        string        `json:"cursor,omitempty"`
	Columns       []string      `json:"columns,omitempty"`
	page          workspacePage
	Done          bool          `json:"done,omitempty"`
	RowCount      *int64        `json:"rowcount,omitempty"`
	LastRowID     *int64        `json:"lastrowid,omitempty"`
	InTransaction *bool         `json:"in_transaction,omitempty"`
	// Incomplete marks rows that a record source could not fully cover.
	Incomplete bool `json:"incomplete,omitempty"`
	// IncompleteReasons names why, when a record reader said so.
	IncompleteReasons []string `json:"incomplete_reasons,omitempty"`
	Names             []string `json:"names,omitempty"`
	Kind              string   `json:"kind,omitempty"`

	page workspacePage
}

// Read exact keys once. The default struct decoder folds case and silently
// merges repeated fields, including duplicate connection handles.
func readFields(d *json.Decoder, max int, take func(string) error) error {
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return errWorkspace
	}
	seen := map[string]bool{}
	for d.More() {
		key, err := d.Token()
		k, ok := key.(string)
		if err != nil || !ok || seen[k] || len(seen) >= max || take(k) != nil {
			return errWorkspace
		}
		seen[k] = true
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') {
		return errWorkspace
	}
	return nil
}

func readString(d *json.Decoder, dest *string) error {
	t, err := d.Token()
	v, ok := t.(string)
	if err != nil || !ok {
		return errWorkspace
	}
	*dest = v
	return nil
}

func readCell(d *json.Decoder) (wireValue, error) {
	var v wireValue
	count := 0
	err := readFields(d, 2, func(k string) error {
		count++
		switch k {
		case "t":
			return readString(d, &v.Type)
		case "v":
			return readString(d, &v.Data)
		}
		return errWorkspace
	})
	if count != 2 {
		return v, errWorkspace
	}
	return v, err
}

func readValuesArray(d *json.Decoder) ([]wireValue, error) {
	if t, err := d.Token(); err != nil || t != json.Delim('[') {
		return nil, errWorkspace
	}
	var out []wireValue
	for d.More() {
		if len(out) >= 999 {
			return nil, errWorkspace
		}
		v, err := readCell(d)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	if t, err := d.Token(); err != nil || t != json.Delim(']') {
		return nil, errWorkspace
	}
	return out, nil
}

func readNamedObject(d *json.Decoder) (map[string]wireValue, error) {
	out := map[string]wireValue{}
	err := readFields(d, 999, func(key string) error {
		v, err := readCell(d)
		out[key] = v
		return err
	})
	return out, err
}

func readRowParams(d *json.Decoder) (workspaceRowParams, error) {
	var row workspaceRowParams
	got := 0
	err := readFields(d, 1, func(k string) error {
		got++
		switch k {
		case "values":
			v, err := readValuesArray(d)
			row.Values = v
			return err
		case "named":
			m, err := readNamedObject(d)
			row.Named = m
			return err
		}
		return errWorkspace
	})
	if err != nil || got != 1 {
		return row, errWorkspace
	}
	return row, nil
}

func parseWorkspaceFrame(b []byte) (workspaceRequestFrame, error) {
	var q workspaceRequestFrame
	if len(b) == 0 || len(b) > workspaceRequest || !utf8.Valid(b) {
		return q, errWorkspace
	}
	d := json.NewDecoder(bytes.NewReader(b))
	fields := map[string]*string{"action": &q.Action, "connection": &q.Connection, "root": &q.Root, "cursor": &q.Cursor, "sql": &q.SQL, "isolation": &q.Isolation, "operation": &q.Operation}
	got := map[string]bool{}
	err := readFields(d, 6, func(k string) error {
		got[k] = true
		if p := fields[k]; p != nil {
			return readString(d, p)
		}
		switch k {
		case "count":
			if err := d.Decode(&q.Count); err != nil || q.Count < 1 || q.Count > pythonruntime.WorkspaceFetchLimit {
				return errWorkspace
			}
			return nil
		case "begin":
			t, err := d.Token()
			v, ok := t.(bool)
			if err != nil || !ok {
				return errWorkspace
			}
			q.Begin = v
			return nil
		case "named":
			m, err := readNamedObject(d)
			q.Named = m
			return err
		case "values":
			v, err := readValuesArray(d)
			q.Values = v
			return err
		case "rows":
			if t, err := d.Token(); err != nil || t != json.Delim('[') {
				return errWorkspace
			}
			q.Rows = []workspaceRowParams{}
			for d.More() {
				if len(q.Rows) >= 256 {
					return errWorkspace
				}
				row, err := readRowParams(d)
				if err != nil {
					return err
				}
				q.Rows = append(q.Rows, row)
			}
			if t, err := d.Token(); err != nil || t != json.Delim(']') {
				return errWorkspace
			}
			return nil
		}
		return errWorkspace
	})
	if err != nil || d.Decode(new(any)) != io.EOF {
		return q, errWorkspace
	}
	required, ok := map[string][]string{
		"connect": {"root"}, "begin": {"connection"}, "rollback": {"connection"}, "commit": {"connection"}, "close": {"connection"},
		"execute": {"connection", "sql"}, "executemany": {"connection", "sql", "rows"},
		"many_open": {"connection", "sql"}, "many_step": {"connection"}, "many_close": {"connection"},
		"fetch": {"connection", "cursor", "count"}, "close_cursor": {"connection", "cursor"},
		"list": {"root"}, "stat": {"root"}, "protected": {"root", "operation"},
	}[q.Action]
	if !ok {
		return q, errWorkspace
	}
	delete(got, "action")
	for _, key := range required {
		if !got[key] {
			return q, errWorkspace
		}
		delete(got, key)
	}
	switch q.Action {
	case "begin":
		delete(got, "isolation")
	case "execute":
		delete(got, "begin")
		delete(got, "isolation")
		if len(got) == 1 && (got["named"] || got["values"]) {
			clear(got)
		}
	case "executemany", "many_open":
		delete(got, "begin")
		delete(got, "isolation")
	case "many_step":
		if len(got) == 1 && (got["named"] || got["values"]) {
			clear(got)
		}
	}
	if len(got) != 0 {
		return q, errWorkspace
	}
	return q, nil
}

type wireValue struct {
	Type string `json:"t"`
	Data string `json:"v"`
}

func (v wireValue) decode() (any, error) {
	switch v.Type {
	case "n":
		if v.Data == "" {
			return nil, nil
		}
	case "i":
		return strconv.ParseInt(v.Data, 10, 64)
	case "f":
		n, err := strconv.ParseFloat(v.Data, 64)
		if err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) {
			return n, nil
		}
	case "s":
		return v.Data, nil
	case "b":
		return base64.StdEncoding.Strict().DecodeString(v.Data)
	}
	return nil, errWorkspace
}
func workspaceValue(x any) (wireValue, error) {
	switch v := x.(type) {
	case nil:
		return wireValue{"n", ""}, nil
	case int64:
		return wireValue{"i", strconv.FormatInt(v, 10)}, nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return wireValue{}, errWorkspace
		}
		return wireValue{"f", strconv.FormatFloat(v, 'g', -1, 64)}, nil
	case string:
		if len(v) > shell.ReaderRowLimit {
			return wireValue{}, errWorkspaceLimit
		}
		if !utf8.ValidString(v) {
			return wireValue{}, errWorkspace
		}
		return wireValue{"s", v}, nil
	case []byte:
		if len(v) > shell.ReaderRowLimit {
			return wireValue{}, errWorkspaceLimit
		}
		return wireValue{"b", base64.StdEncoding.EncodeToString(v)}, nil
	}
	return wireValue{}, errWorkspace
}

func decodeParameters(values []wireValue, named map[string]wireValue) (shell.Parameters, error) {
	p := shell.Parameters{Named: map[string]any{}}
	for _, cell := range values {
		v, err := cell.decode()
		if err != nil {
			return p, err
		}
		p.Positional = append(p.Positional, v)
	}
	for name, cell := range named {
		v, err := cell.decode()
		if err != nil {
			return p, err
		}
		p.Named[name] = v
	}
	return p, nil
}

func (q workspaceRequestFrame) parameters() (shell.Parameters, error) {
	return decodeParameters(q.Values, q.Named)
}

func (q workspaceRequestFrame) rowParameters() ([]shell.Parameters, error) {
	out := make([]shell.Parameters, len(q.Rows))
	for i, row := range q.Rows {
		p, err := decodeParameters(row.Values, row.Named)
		if err != nil {
			return nil, err
		}
		out[i] = p
	}
	return out, nil
}
