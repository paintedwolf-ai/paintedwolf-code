package recordrelations

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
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
	Op      RequestOp
	// Columns are the columns the statements set, including to an explicit NULL.
	Columns []string
	// Values is the row after the statement and Before the row it read.
	Values map[string]any
	Before map[string]any
	// ID is the host-minted ID of an inserted row.
	ID      any
	Settles SettlementTiming
	Effect  EffectClass
}

// Clone returns a copy that shares no memory with r.
func (r WriteRequest) Clone() WriteRequest {
	r.Columns = slices.Clone(r.Columns)
	r.Values = CloneRow(r.Values)
	r.Before = CloneRow(r.Before)
	r.ID = CloneScalar(r.ID)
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
	Relation Name              `json:"relation"`
	Service  string            `json:"service"`
	Op       RequestOp         `json:"op"`
	Columns  []string          `json:"columns,omitempty"`
	Values   map[string]Scalar `json:"values,omitempty"`
	Before   map[string]Scalar `json:"before,omitempty"`
	ID       *Scalar           `json:"id,omitempty"`
	Settles  SettlementTiming  `json:"settles"`
	Effect   EffectClass       `json:"effect,omitempty"`
}

// EncodeRequests stores requests in the order the statements ran.
func EncodeRequests(reqs []WriteRequest) ([]byte, error) {
	stored := make([]storedRequest, len(reqs))
	for i, r := range reqs {
		s := storedRequest{Relation: r.Relation, Service: r.Service, Op: r.Op, Columns: r.Columns, Settles: r.Settles, Effect: r.Effect}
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
		r := WriteRequest{Relation: s.Relation, Service: s.Service, Op: s.Op, Columns: s.Columns, Settles: s.Settles, Effect: s.Effect}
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

// HostOwnedError reports a write that named a host-owned column or rowid alias
// (COMMAND_DATABASE_HOST_OWNED).
type HostOwnedError struct {
	Table  string
	Column string
}

func (e *HostOwnedError) Error() string {
	return fmt.Sprintf("host-owned column %s.%s cannot be written", e.Table, e.Column)
}

// RequestInvalidError is a typed refusal of a record request, by the statement
// rules or by the service that owns the rows (COMMAND_PLAN_INVALID).
type RequestInvalidError struct {
	Table   string
	Reason  string
	RowID   string
	Trigger string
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
