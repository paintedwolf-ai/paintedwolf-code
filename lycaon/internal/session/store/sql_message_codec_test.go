package store

import (
	"database/sql"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every declared JSON column round-trips its message field, and every JSON
// column of the messages row is written by the codec.
func TestEveryMessageJSONColumnRoundTrips(t *testing.T) {
	seen := map[string]bool{}
	for _, column := range messageJSONColumns {
		if seen[column.name] {
			t.Fatalf("column %s is declared twice", column.name)
		}
		seen[column.name] = true
		var msg api.Message
		fill(reflect.ValueOf(column.field(&msg)).Elem(), 0)
		want, err := json.Marshal(column.field(&msg))
		if err != nil {
			t.Fatalf("%s: marshal filled field: %v", column.name, err)
		}
		encoded, err := encodeMessageJSONFields(msg)
		if err != nil {
			t.Fatalf("%s: encode: %v", column.name, err)
		}
		if !column.cell(&encoded).Valid {
			t.Fatalf("%s: filled field was not written", column.name)
		}
		decoded, err := messageFromRow(encoded)
		if err != nil {
			t.Fatalf("%s: decode: %v", column.name, err)
		}
		got, _ := json.Marshal(column.field(&decoded))
		if string(got) != string(want) {
			t.Errorf("%s round trip:\n got %s\nwant %s", column.name, got, want)
		}
		unreadable := db.ListSessionMessagesRow{}
		*column.cell(&unreadable) = sql.NullString{String: "{", Valid: true}
		decoded, err = messageFromRow(unreadable)
		if err != nil || !reflect.ValueOf(column.field(&decoded)).Elem().IsZero() {
			t.Errorf("%s: unreadable column decoded as %v (%v)", column.name, column.field(&decoded), err)
		}
	}

	var full api.Message
	for _, column := range messageJSONColumns {
		fill(reflect.ValueOf(column.field(&full)).Elem(), 0)
	}
	full.NavigationRefs = []api.NavigationReference{}
	encoded, err := encodeMessageJSONFields(full)
	if err != nil {
		t.Fatalf("encode full message: %v", err)
	}
	row := reflect.ValueOf(encoded)
	for i := range row.NumField() {
		field := row.Type().Field(i)
		if field.Type != reflect.TypeOf(sql.NullString{}) || !strings.HasSuffix(field.Tag.Get("json"), "_json") {
			continue
		}
		if !row.Field(i).Interface().(sql.NullString).Valid {
			t.Errorf("JSON column %s is not written by the message codec", field.Tag.Get("json"))
		}
	}
}

// fill sets every exported field reachable from v to a non-zero value. Types
// with their own JSON codec are unions whose variants exclude one another, so
// they stay zero.
func fill(v reflect.Value, depth int) {
	if depth > 6 || !v.CanSet() {
		return
	}
	if implementsJSONCodec(v.Type()) {
		return
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(1)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1)
	case reflect.Pointer:
		if implementsJSONCodec(v.Type().Elem()) {
			return
		}
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem(), depth+1)
	case reflect.Slice:
		if implementsJSONCodec(v.Type().Elem()) {
			return
		}
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(v.Index(0), depth+1)
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String || implementsJSONCodec(v.Type().Elem()) {
			return
		}
		v.Set(reflect.MakeMap(v.Type()))
		elem := reflect.New(v.Type().Elem()).Elem()
		fill(elem, depth+1)
		v.SetMapIndex(reflect.ValueOf("x").Convert(v.Type().Key()), elem)
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				fill(v.Field(i), depth+1)
			}
		}
	case reflect.Array:
		for i := 0; i < v.Len(); i++ {
			fill(v.Index(i), depth+1)
		}
	case reflect.Uintptr:
		v.SetUint(1)
	case reflect.Invalid, reflect.Complex64, reflect.Complex128, reflect.Chan, reflect.Func, reflect.Interface, reflect.UnsafePointer:
		// These have no concrete JSON value to synthesize from the field type.
	}
}

// implementsJSONCodec reports whether t carries a custom UnmarshalJSON codec
// (e.g. a discriminated union whose variants exclude one another). Generated
// structs that only define MarshalJSON to default nil slices/maps are ordinary
// structs and should still be populated by fill.
func implementsJSONCodec(t reflect.Type) bool {
	unmarshaler := reflect.TypeOf((*json.Unmarshaler)(nil)).Elem()
	return reflect.PointerTo(t).Implements(unmarshaler)
}
