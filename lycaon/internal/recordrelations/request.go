package recordrelations

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/workflow/review/reviewdetails"
	"github.com/lycaon/lycaon/pkg/api"
)

// RequestOp is the row operation a request asks for.
type RequestOp string

const (
	RequestInsert RequestOp = "insert"
	RequestUpdate RequestOp = "update"
	RequestDelete RequestOp = "delete"
)

// WriteRequest is one row change a SQL transaction asked a host service to make.
type WriteRequest struct {
	Relation Name
	// Service is the host service the relation's write declaration names.
	Service string
	// Operation is the declared write that the row was admitted as.
	Operation string
	Op        RequestOp
	// Columns are the columns the statements set, including to an explicit NULL.
	Columns []string
	// Values is the row after the statement and Before the row it read.
	Values map[string]any
	Before map[string]any
	// ID is the host-minted ID of an inserted row.
	ID      any
	Settles SettlePoint
	// Turn is what the row does to the turn of its call once it is applied.
	Turn   api.TurnEffectKind
	Effect EffectClass
	// Position is the request's place among the requests of its commit, from 1.
	Position int
	// Copied says that the row's text may come from saved rows, or from text that
	// this app did not author, rather than from the agent's own words. The service
	// keeps that with what it stores.
	Copied bool
	// Prepared is the complete form its service gave the request. The service
	// applies it unchanged.
	Prepared json.RawMessage
}

// Text returns the text of a column without the space around it, or nothing when
// the column is empty.
func (r WriteRequest) Text(column string) string {
	text, _ := r.Values[column].(string)
	return strings.TrimSpace(text)
}

// Texts returns the texts of a column that holds a JSON array of them. It
// refuses any other value.
func (r WriteRequest) Texts(column string) ([]string, error) {
	var texts []string
	if r.Values[column] == nil {
		return nil, nil
	}
	if json.Unmarshal([]byte(r.Text(column)), &texts) != nil || texts == nil {
		return nil, r.RefuseValue(column, "json_array_of_texts_required")
	}
	return texts, nil
}

// RefuseValue refuses the value of a column for a reason the agent can act on.
func (r WriteRequest) RefuseValue(column, reason string) error {
	return r.Refuse(policycode.ToolArgsInvalid, map[string]any{"field": column, "reason": reason})
}

// Refuse refuses the request with a policy code and its facts.
func (r WriteRequest) Refuse(code policycode.Code, data map[string]any) error {
	return &RequestRefusedError{Relation: r.Relation, Position: r.Position, Code: code, Data: data}
}

// Clone returns a copy that shares no memory with r.
func (r WriteRequest) Clone() WriteRequest {
	r.Columns = slices.Clone(r.Columns)
	r.Values = CloneRow(r.Values)
	r.Before = CloneRow(r.Before)
	r.ID = CloneScalar(r.ID)
	r.Prepared = bytes.Clone(r.Prepared)
	return r
}

// CloneRow copies a row and the bytes its values hold.
func CloneRow(in map[string]any) map[string]any {
	out := maps.Clone(in)
	for k, v := range out {
		out[k] = CloneScalar(v)
	}
	return out
}

type storedRequest struct {
	Relation  Name               `json:"relation"`
	Service   string             `json:"service"`
	Operation string             `json:"operation"`
	Op        RequestOp          `json:"op"`
	Columns   []string           `json:"columns,omitempty"`
	Values    map[string]Scalar  `json:"values,omitempty"`
	Before    map[string]Scalar  `json:"before,omitempty"`
	ID        *Scalar            `json:"id,omitempty"`
	Settles   SettlePoint        `json:"settles"`
	Turn      api.TurnEffectKind `json:"turn,omitempty"`
	Effect    EffectClass        `json:"effect,omitempty"`
	Position  int                `json:"position"`
	Copied    bool               `json:"copied,omitempty"`
	Prepared  json.RawMessage    `json:"prepared,omitempty"`
}

// EncodeRequests stores requests in the order the statements ran.
func EncodeRequests(reqs []WriteRequest) ([]byte, error) {
	stored := make([]storedRequest, len(reqs))
	for i, r := range reqs {
		s := storedRequest{Relation: r.Relation, Service: r.Service, Operation: r.Operation, Op: r.Op, Columns: r.Columns, Settles: r.Settles, Turn: r.Turn, Effect: r.Effect, Position: r.Position, Copied: r.Copied, Prepared: r.Prepared}
		var err error
		if s.Values, err = encodeRow(r.Values); err != nil {
			return nil, fmt.Errorf("%s: %w", r.Relation, err)
		}
		if s.Before, err = encodeRow(r.Before); err != nil {
			return nil, fmt.Errorf("%s: %w", r.Relation, err)
		}
		if r.ID != nil {
			id, err := EncodeScalar(r.ID)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", r.Relation, err)
			}
			s.ID = &id
		}
		stored[i] = s
	}
	return json.Marshal(stored)
}

// DecodeRequests restores what EncodeRequests stored. It refuses a shape this
// build does not know instead of dropping part of an approved request.
func DecodeRequests(raw []byte) ([]WriteRequest, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var stored []storedRequest
	if err := dec.Decode(&stored); err != nil {
		return nil, err
	}
	if len(stored) == 0 {
		return nil, errors.New("no stored requests")
	}
	out := make([]WriteRequest, len(stored))
	for i, s := range stored {
		switch s.Op {
		case RequestInsert, RequestUpdate, RequestDelete:
		default:
			return nil, fmt.Errorf("unknown request operation %q", s.Op)
		}
		r := WriteRequest{Relation: s.Relation, Service: s.Service, Operation: s.Operation, Op: s.Op, Columns: s.Columns, Settles: s.Settles, Turn: s.Turn, Effect: s.Effect, Position: s.Position, Copied: s.Copied, Prepared: s.Prepared}
		var err error
		if r.Values, err = decodeRow(s.Values); err != nil {
			return nil, err
		}
		if r.Before, err = decodeRow(s.Before); err != nil {
			return nil, err
		}
		if s.ID != nil {
			if r.ID, err = s.ID.Value(); err != nil {
				return nil, err
			}
		}
		out[i] = r
	}
	return out, nil
}

func encodeRow(in map[string]any) (map[string]Scalar, error) {
	if in == nil {
		return nil, nil
	}
	out := make(map[string]Scalar, len(in))
	for k, v := range in {
		s, err := EncodeScalar(v)
		if err != nil {
			return nil, err
		}
		out[k] = s
	}
	return out, nil
}

func decodeRow(in map[string]Scalar) (map[string]any, error) {
	if in == nil {
		return nil, nil
	}
	out := make(map[string]any, len(in))
	for k, s := range in {
		v, err := s.Value()
		if err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, nil
}

// RequestRefusedError is a refusal with a declared policy code. It refuses the
// whole commit and names the request it is about.
type RequestRefusedError struct {
	Relation Name            `json:"relation"`
	Position int             `json:"position"`
	Code     policycode.Code `json:"code"`
	Data     map[string]any  `json:"data,omitempty"`
	// Review is what a refused review verdict lacks, as its policies read it.
	Review *reviewdetails.Details `json:"review,omitempty"`
}

func (e *RequestRefusedError) Error() string {
	return fmt.Sprintf("request %d to %s refused (%s)", e.Position, e.Relation, e.Code)
}

// RejectCode returns the policy code.
func (e *RequestRefusedError) RejectCode() policycode.Code { return e.Code }

// RejectData returns the code's facts and the row they are about. The tool is
// the one that ran the statement, never the one that shares the code.
func (e *RequestRefusedError) RejectData() map[string]any {
	data := maps.Clone(e.Data)
	if data == nil {
		data = map[string]any{}
	}
	delete(data, "tool")
	data["record_relation"], data["database_row"] = string(e.Relation), e.Position
	return data
}

// UnmarshalJSON restores a stored refusal with its whole numbers as integers.
func (e *RequestRefusedError) UnmarshalJSON(raw []byte) error {
	type stored RequestRefusedError
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode((*stored)(e)); err != nil {
		return err
	}
	for k, v := range e.Data {
		e.Data[k] = plainNumbers(v)
	}
	return nil
}

func plainNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		f, _ := x.Float64()
		return f
	case []any:
		for i := range x {
			x[i] = plainNumbers(x[i])
		}
	case map[string]any:
		for k := range x {
			x[k] = plainNumbers(x[k])
		}
	}
	return v
}

// HostOwnedError reports a write that named one or more host-owned columns or
// rowid aliases (COMMAND_DATABASE_HOST_OWNED).
type HostOwnedError struct {
	Table   string
	Column  string
	Columns []string
	Allowed []string
}

func (e *HostOwnedError) Error() string {
	if len(e.Columns) > 1 {
		return fmt.Sprintf("host-owned columns %s (%s) cannot be written", e.Table, strings.Join(e.Columns, ", "))
	}
	return fmt.Sprintf("host-owned column %s.%s cannot be written", e.Table, e.Column)
}

// HostFaultError is a record write that failed through no value of it.
type HostFaultError struct {
	Relation string
	What     string
}

func (e *HostFaultError) Error() string { return e.Relation + ": " + e.What }

// RequestInvalidError is a typed refusal of a record request, by the statement
// rules or by the service that owns the rows (COMMAND_PLAN_INVALID).
type RequestInvalidError struct {
	Table   string
	Reason  string
	RowID   string
	Trigger string
	// Accepts lists the statements that the table takes from this actor.
	Accepts []string
}

func (e *RequestInvalidError) Error() string {
	if e.Table == "" {
		return fmt.Sprintf("request write refused (%s)", e.Reason)
	}
	detail := ""
	if e.Trigger != "" {
		detail = ", trigger " + e.Trigger
	} else if e.RowID != "" {
		detail = ", row " + e.RowID
	}
	return fmt.Sprintf("request write to %s refused (%s%s)", e.Table, e.Reason, detail)
}
