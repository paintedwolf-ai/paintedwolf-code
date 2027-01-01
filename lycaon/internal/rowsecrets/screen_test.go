package rowsecrets_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/rowsecrets"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
)

const (
	managedValue = "quiet-otter-river-4471"
	plainValue   = "amber-falcon-stone-9023"
	ownID        = "0198f1aa-7c11-7000-8000-000000000001"
	foundID      = "0198f1aa-7c11-7000-8000-000000000002"
)

// seen keeps everything that a commit shows to a check, a service or a person.
type seen struct {
	recordcommits.Service
	requests []recordrelations.WriteRequest
}

func (s *seen) look(requests []recordrelations.WriteRequest) {
	for _, r := range requests {
		s.requests = append(s.requests, r.Clone())
	}
}

func (s *seen) Validate(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, _ recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	s.look(requests)
	return nil
}

func (s *seen) Apply(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	s.look(requests)
	return make([]recordcommits.RowResult, len(requests)), nil
}

func (s *seen) Prepare(_ context.Context, _ recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
	s.look(requests)
	return make([]json.RawMessage, len(requests)), nil
}

func screening(t *testing.T) (*secretmatch.Matcher, context.Context) {
	t.Helper()
	matcher, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "build matcher", err)
	fingerprinter, err := secretmatch.NewFingerprinter(bytes.Repeat([]byte{0x5a}, 32))
	testutil.FailErr(t, "create fingerprinter", err)
	matcher.SetFingerprinter(fingerprinter)
	return matcher, secretmatch.WithScreeningValues(t.Context(), []secretmatch.Remembered{
		{Secret: managedValue, Name: "TOKEN", RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle, Source: secretmatch.SourceRememberedMatch, Reference: secretmatch.ReferenceToken(ownID), NonDisclosable: true},
		{Secret: plainValue, Name: "PASSWORD", Title: "A value in a file", Source: secretmatch.SourceRememberedMatch},
	})
}

// No column of any writable relation takes a secret value past the commit: no
// check, service, card or stored record sees it. A reference that a row states
// arrives as it was written, and so does every other text.
func TestNoRowTakesASecretValue(t *testing.T) {
	matcher, ctx := screening(t)
	own, other := secretmatch.ReferenceToken(ownID), secretmatch.ReferenceToken(foundID)
	given := "a " + managedValue + " b " + plainValue + " c " + other
	kept := "a " + own + " b " + secretmatch.RedactedMarker + " c " + other
	columns := 0
	for _, relation := range recordrelations.All() {
		if relation.Write == nil {
			continue
		}
		for _, op := range relation.Write.Operations {
			bench := recordcommitstest.New(t, "s")
			service := &seen{}
			bench.Services = map[string]recordcommits.Service{op.Service: service}
			bench.Store = bench.NewStore()
			request := recordrelations.WriteRequest{Relation: relation.Name, Service: op.Service, Operation: op.ID, Op: recordrelations.RequestInsert, Settles: op.Settles, Effect: op.Effect, Values: map[string]any{}}
			want := map[string]any{}
			for _, name := range slices.Sorted(maps.Keys(relation.Write.Columns)) {
				spec := relation.Write.Columns[name]
				if spec.Authority != recordrelations.ColumnAgent || !spec.KeepsText() {
					continue
				}
				columns++
				request.Columns = append(request.Columns, name)
				request.Values[name], want[name] = given, kept
				if spec.Shape == recordrelations.ShapeJSON {
					request.Values[name] = fmt.Sprintf(`{"list":[%q,7,null],%q:true}`, given, managedValue)
					want[name] = fmt.Sprintf(`{"list":[%q,7,null],%q:true}`, kept, own)
				}
			}
			if len(request.Columns) == 0 {
				continue
			}
			var found rowsecrets.Found
			call := bench.Store.Begin("s", "call", "s")
			proposal, err := call.Propose(ctx, "operation", []recordrelations.WriteRequest{request}, recordcommits.Admission{
				Screen: func(ctx context.Context, requests []recordrelations.WriteRequest) error {
					now, err := rowsecrets.Screen(ctx, matcher, nil, requests)
					found = found.With(now)
					return err
				},
				Admit: func(_ context.Context, requests []recordrelations.WriteRequest) (map[string]recordcommits.Preparer, error) {
					service.look(requests)
					return map[string]recordcommits.Preparer{op.Service: service}, nil
				},
				Approve: func(ctx context.Context, requests []recordrelations.WriteRequest, answered recordcommits.Answered) error {
					service.look(requests)
					requests, err := answered(ctx, "approval")
					service.look(requests)
					return err
				},
			})
			testutil.FailErr(t, op.ID, err)
			_, err = call.Commit(ctx, proposal)
			testutil.FailErr(t, op.ID, err)
			for _, r := range service.requests {
				for name, value := range want {
					if !sameText(r.Values[name], value) {
						t.Errorf("%s.%s became %v, not %v", op.ID, name, r.Values[name], value)
					}
				}
			}
			var stored string
			testutil.FailErr(t, "read the record", bench.DB().QueryRowContext(t.Context(), `SELECT coalesce(commit_requests,'') || coalesce(end_requests,'') FROM record_commits`).Scan(&stored))
			if len(service.requests) < 5 || strings.Contains(stored, managedValue) || strings.Contains(stored, plainValue) {
				t.Errorf("%s: %d views, record %s", op.ID, len(service.requests), stored)
			}
			if len(found.References) != len(request.Columns) || len(found.Masked) != len(request.Columns) {
				t.Errorf("%s: told of %+v", op.ID, found)
			}
		}
	}
	if columns == 0 {
		t.Fatal("no relation takes text from an agent")
	}
}

// sameText compares two JSON texts by what they hold and others as they are.
func sameText(got, want any) bool {
	var a, b any
	text, _ := got.(string)
	expected, _ := want.(string)
	if json.Unmarshal([]byte(text), &a) != nil || json.Unmarshal([]byte(expected), &b) != nil {
		return text == expected
	}
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	return bytes.Equal(left, right)
}

// A value can hide in a number, in bytes and in a JSON number. What holds none
// stays exactly as it was written.
func TestEveryKindOfValueIsScreened(t *testing.T) {
	matcher, ctx := screening(t)
	ctx = secretmatch.WithScreeningValues(ctx, []secretmatch.Remembered{{Secret: "48291357", Name: "PIN", Source: secretmatch.SourceRememberedMatch}})
	relations := []recordrelations.Relation{{Name: "r", Write: &recordrelations.WriteSpec{Columns: map[string]recordrelations.WriteColumnSpec{
		"text": {Authority: recordrelations.ColumnAgent, Shape: recordrelations.ShapeText},
		"json": {Authority: recordrelations.ColumnAgent, Shape: recordrelations.ShapeJSON},
	}}}}
	mask := secretmatch.RedactedMarker
	for _, c := range []struct {
		column string
		value  any
		want   any
	}{
		{"text", int64(48291357), mask},
		{"text", float64(48291357), mask},
		{"text", []byte("pin 48291357"), []byte("pin " + mask)},
		{"json", `[48291357, 1.50]`, `["` + mask + `",1.50]`},
		{"json", `not json 48291357`, `not json ` + mask},
		{"json", `{"a": 1.50,  "b":"<x>"}`, `{"a": 1.50,  "b":"<x>"}`},
		{"text", int64(7), int64(7)},
		{"text", nil, nil},
	} {
		requests := []recordrelations.WriteRequest{{Relation: "r", Columns: []string{c.column}, Values: map[string]any{c.column: c.value}}}
		_, err := rowsecrets.Screen(ctx, matcher, relations, requests)
		testutil.FailErr(t, "screen", err)
		if got := requests[0].Values[c.column]; fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("%s %v became %v, not %v", c.column, c.value, got, c.want)
		}
	}
	if _, err := rowsecrets.Screen(ctx, matcher, relations, []recordrelations.WriteRequest{{Relation: "other"}}); err == nil {
		t.Error("a row of an undeclared relation passed")
	}
}
