package portablepython

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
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

var errWorkspace = errors.New("invalid workspace request")

type workspaceRequestFrame struct {
	Action     string               `json:"action"`
	Connection string               `json:"connection"`
	Cursor     string               `json:"cursor"`
	Root       string               `json:"root"`
	SQL        string               `json:"sql"`
	Values     []wireValue          `json:"values"`
	Named      map[string]wireValue `json:"named"`
	Count      uint8                `json:"count"`
	Operation  string               `json:"operation"`
}
type workspaceReply struct {
	Error      string   `json:"error,omitempty"`
	Code       string   `json:"code,omitempty"`
	Connection string   `json:"connection,omitempty"`
	Cursor     string   `json:"cursor,omitempty"`
	Columns    []string `json:"columns,omitempty"`
	Done       bool     `json:"done,omitempty"`
	// Incomplete marks rows that a record source could not fully cover.
	Incomplete bool `json:"incomplete,omitempty"`
	// IncompleteReasons names why, when a record reader said so.
	IncompleteReasons []string `json:"incomplete_reasons,omitempty"`
	Names             []string `json:"names,omitempty"`
	Kind              string   `json:"kind,omitempty"`

	page workspacePage
}

// Only the rows are buffered. A step that reaches the end or spills a row
// to the next page can still change what we know about this page.
type workspacePage struct {
	data  []byte
	count uint8
}

func (r workspaceReply) pageEnd() ([]byte, error) {
	if !r.Done && !r.Incomplete && len(r.IncompleteReasons) == 0 {
		return []byte("]}"), nil
	}
	meta, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	// Close the array and append the remaining object fields.
	return append([]byte("],"), meta[1:]...), nil
}

func (r *workspaceReply) addRow(row []byte, incomplete bool, reasons []string, limit int) (bool, error) {
	p := &r.page
	if p.data == nil {
		p.data = []byte(`{"rows":[`)
	}
	// Size this step without marking the reply. Only the final cursor
	// coverage, including any spill or end step, determines its warning.
	step := workspaceReply{Done: row == nil, Incomplete: incomplete, IncompleteReasons: reasons}
	end, err := step.pageEnd()
	if err != nil {
		return false, err
	}
	separator := ""
	if p.count > 0 && row != nil {
		separator = ","
	}
	if len(p.data)+len(separator)+len(row)+len(end) > limit {
		return false, nil // The guest can fetch the end marker separately.
	}
	r.Done = step.Done
	p.data = append(p.data, separator...)
	p.data = append(p.data, row...)
	if row != nil {
		p.count++
	}
	return true, nil
}

func (r workspaceReply) encode(limit int) ([]byte, bool) {
	if r.page.data != nil {
		if r.page.count == 0 && !r.Done {
			return nil, false
		}
		end, err := r.pageEnd()
		return append(r.page.data, end...), err == nil
	}
	data, err := json.Marshal(r)
	return data, err == nil && len(data) <= limit
}

func encodeWorkspaceRow(row []any) ([]byte, error) {
	values := make([]wireValue, len(row))
	for i, v := range row {
		cell, err := workspaceValue(v)
		if err != nil {
			return nil, err
		}
		values[i] = cell
	}
	return json.Marshal(values)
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

func parseWorkspaceFrame(b []byte) (workspaceRequestFrame, error) {
	var q workspaceRequestFrame
	if len(b) == 0 || len(b) > workspaceRequest || !utf8.Valid(b) {
		return q, errWorkspace
	}
	d := json.NewDecoder(bytes.NewReader(b))
	fields := map[string]*string{"action": &q.Action, "connection": &q.Connection, "root": &q.Root, "cursor": &q.Cursor, "sql": &q.SQL, "operation": &q.Operation}
	got := map[string]bool{}
	err := readFields(d, 4, func(k string) error {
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
		case "named":
			q.Named = map[string]wireValue{}
			return readFields(d, 999, func(key string) error {
				v, err := readCell(d)
				q.Named[key] = v
				return err
			})
		case "values":
			if t, err := d.Token(); err != nil || t != json.Delim('[') {
				return errWorkspace
			}
			for d.More() {
				if len(q.Values) >= 999 {
					return errWorkspace
				}
				v, err := readCell(d)
				if err != nil {
					return errWorkspace
				}
				q.Values = append(q.Values, v)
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
		"connect": {"root"}, "rollback": {"connection"}, "close": {"connection"},
		"execute": {"connection", "sql"}, "fetch": {"connection", "cursor", "count"},
		"close_cursor": {"connection", "cursor"}, "list": {"root"}, "stat": {"root"}, "protected": {"root", "operation"},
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
	if len(got) != 0 && !(q.Action == "execute" && len(got) == 1 && (got["named"] || got["values"])) {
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
		if !utf8.ValidString(v) || len(v) > shell.ReaderRowLimit {
			return wireValue{}, errWorkspace
		}
		return wireValue{"s", v}, nil
	case []byte:
		if len(v) > shell.ReaderRowLimit {
			return wireValue{}, errWorkspace
		}
		return wireValue{"b", base64.StdEncoding.EncodeToString(v)}, nil
	}
	return wireValue{}, errWorkspace
}

func (q workspaceRequestFrame) parameters() (shell.Parameters, error) {
	p := shell.Parameters{Named: map[string]any{}}
	for _, cell := range q.Values {
		v, err := cell.decode()
		if err != nil {
			return p, err
		}
		p.Positional = append(p.Positional, v)
	}
	for name, cell := range q.Named {
		v, err := cell.decode()
		if err != nil {
			return p, err
		}
		p.Named[name] = v
	}
	return p, nil
}
