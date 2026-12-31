package store

import (
	"reflect"
	"slices"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Inspector gates keep their fields in rows of their own, a record is
// superseded only after it was stored, and display names follow the folders
// that are attached when it is read.
var fieldsKeptElsewhere = []string{
	"RecordID", "SupersededBy", "recordPathIndex.rooted.display", "paths.display", "sourceRowIndex", "hasSourceRowIndex",
	"GateType", "Slot", "RunID", "GateVerdict", "Summary", "Artifacts", "InspectorAgent", "GateModel", "Attempt", "HeadSHA", "RecordedAt",
}

func TestEveryFieldOfAnEvidenceRecordComesBackFromTheStore(t *testing.T) {
	st := newSQLTestStore(t)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	var rec evidence.Record
	var aux evidence.RecordAux
	next := 0
	fillFields(reflect.ValueOf(&rec).Elem(), &next)
	fillFields(reflect.ValueOf(&aux).Elem(), &next)
	evidence.ApplyRecordAux(&rec, aux)
	rec.Kind, rec.Handle = "http_response", "http_response#1"
	if empty := emptyFields(reflect.ValueOf(rec), ""); len(empty) > 0 {
		t.Fatalf("fields %v need a value here, and a place in the store", empty)
	}

	testutil.FailErr(t, "store record", st.Evidence.UpsertEvidenceRecord(t.Context(), sess.ID, rec))
	ledger, err := st.Evidence.LoadLedger(t.Context(), sess.ID)
	testutil.FailErr(t, "load ledger", err)
	loaded := ledger.Handles[rec.Handle]
	stored, read := reflect.ValueOf(rec), reflect.ValueOf(loaded)
	for i, field := range reflect.VisibleFields(stored.Type()) {
		if field.IsExported() && !slices.Contains(fieldsKeptElsewhere, field.Name) && !reflect.DeepEqual(stored.Field(i).Interface(), read.Field(i).Interface()) {
			t.Errorf("%s = %+v after the store, was %+v", field.Name, read.Field(i), stored.Field(i))
		}
	}
	if got, want := evidence.CloneRecordForStore(loaded), evidence.CloneRecordForStore(rec); !reflect.DeepEqual(got, want) {
		t.Errorf("index fields after the store\n%+v\nwere\n%+v", got, want)
	}
}

// fillFields gives every settable field a value of its own.
func fillFields(v reflect.Value, next *int) {
	*next++
	switch v.Kind() {
	case reflect.String:
		v.SetString("v" + strconv.Itoa(*next))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int64:
		v.SetInt(int64(*next))
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillFields(v.Elem(), next)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fillFields(v.Index(0), next)
	case reflect.Map:
		key, value := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fillFields(key, next)
		fillFields(value, next)
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(key, value)
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				fillFields(v.Field(i), next)
			}
		}
	default:
	}
}

func emptyFields(v reflect.Value, within string) []string {
	var empty []string
	for i := range v.NumField() {
		name := within + v.Type().Field(i).Name
		switch field := v.Field(i); {
		case slices.Contains(fieldsKeptElsewhere, name):
		case field.Kind() == reflect.Struct:
			empty = append(empty, emptyFields(field, name+".")...)
		case field.IsZero():
			empty = append(empty, name)
		}
	}
	return empty
}
