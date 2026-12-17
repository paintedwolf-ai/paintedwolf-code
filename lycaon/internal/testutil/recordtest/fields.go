// Package recordtest checks that a reader's typed result is accounted for by
// the record relations it feeds.
package recordtest

import (
	"encoding"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

// AccountFields checks that every field reachable from the result types is a
// same-named column of the relations, or is mapped or dropped by one of their
// catalog entries, and that every catalog field entry names a reachable field.
// As a control, removing any entry for a field that is not a same-named column,
// or adding one for a field the types do not have, must each be reported.
func AccountFields(t testing.TB, results []reflect.Type, relations ...recordrelations.Name) {
	t.Helper()
	catalog, err := recordrelations.Load()
	if err != nil {
		t.Fatalf("load record catalog: %v", err)
	}
	columns := map[string]bool{}
	entries := map[string]recordrelations.Field{}
	for _, name := range relations {
		entry, ok := catalog.Relations[name]
		rel, compiled := recordrelations.Lookup(string(name))
		if !ok || !compiled {
			t.Fatalf("record relation %s is not in the catalog", name)
		}
		if entry.ResultUntypedUntil != "" {
			t.Fatalf("record relation %s is marked untyped until %s but has a typed reader", name, entry.ResultUntypedUntil)
		}
		for _, c := range slices.Concat(rel.Columns, rel.Arguments) {
			columns[c] = true
		}
		for _, f := range entry.Fields {
			entries[f.Field] = f
		}
	}
	if problems := unaccounted(results, columns, entries); len(problems) > 0 {
		t.Fatalf("result fields not accounted by %v:\n%s", relations, strings.Join(problems, "\n"))
	}
	controls := 0
	for _, key := range slices.Sorted(maps.Keys(entries)) {
		if columns[key[strings.LastIndexByte(key, '.')+1:]] {
			continue // The entry overrides a same-named column.
		}
		controls++
		without := maps.Clone(entries)
		delete(without, key)
		if len(unaccounted(results, columns, without)) == 0 {
			t.Errorf("control: removing the entry for %s is not reported", key)
		}
	}
	if controls == 0 {
		t.Error("control: no entry accounts for a field that is not a same-named column")
	}
	stale := maps.Clone(entries)
	stale["recordtest.absent.field"] = recordrelations.Field{Field: "recordtest.absent.field", Drop: recordrelations.DropUnhomed}
	if len(unaccounted(results, columns, stale)) == 0 {
		t.Error("control: an entry for an absent field is not reported")
	}
}

// unaccounted walks each named struct type once. A field is keyed by its
// declaring type and JSON name; a drop accounts for everything below it.
func unaccounted(results []reflect.Type, columns map[string]bool, entries map[string]recordrelations.Field) []string {
	var problems []string
	used := map[string]bool{}
	visited := map[reflect.Type]bool{}
	var walk func(reflect.Type)
	walk = func(typ reflect.Type) {
		typ = element(typ)
		if typ.Kind() != reflect.Struct || leaf(typ) || visited[typ] {
			return
		}
		visited[typ] = true
		for i := range typ.NumField() {
			field := typ.Field(i)
			name, ok := jsonName(field)
			if !ok {
				continue
			}
			if name == "" {
				walk(field.Type) // An embedded struct's fields are its own.
				continue
			}
			key := typ.String() + "." + name
			entry, accounted := entries[key]
			used[key] = accounted
			switch {
			case accounted && entry.Drop != "":
				continue
			case !accounted && !columns[name]:
				problems = append(problems, key)
			}
			walk(field.Type)
		}
	}
	for _, typ := range results {
		walk(typ)
	}
	for _, key := range slices.Sorted(maps.Keys(entries)) {
		if !used[key] {
			problems = append(problems, fmt.Sprintf("%s: entry names no reachable field", key))
		}
	}
	return problems
}

// element strips pointers, slices, arrays and maps down to the value type.
// A byte slice is a value of its own.
func element(typ reflect.Type) reflect.Type {
	for {
		switch typ.Kind() {
		case reflect.Pointer:
			typ = typ.Elem()
		case reflect.Slice, reflect.Array:
			if typ.Elem().Kind() == reflect.Uint8 {
				return typ
			}
			typ = typ.Elem()
		case reflect.Map:
			typ = typ.Elem()
		default:
			return typ
		}
	}
}

var textMarshaler = reflect.TypeFor[encoding.TextMarshaler]()

// leaf reports a struct that encodes as one value, such as time.Time.
func leaf(typ reflect.Type) bool {
	return typ.Implements(textMarshaler) || reflect.PointerTo(typ).Implements(textMarshaler)
}

// jsonName returns a field's JSON name, or "" for an embedded struct whose
// fields are inlined. Unexported and "-" fields are not encoded.
func jsonName(field reflect.StructField) (string, bool) {
	tag, _, _ := strings.Cut(field.Tag.Get("json"), ",")
	switch {
	case tag == "-":
		return "", false
	case field.Anonymous && tag == "" && element(field.Type).Kind() == reflect.Struct:
		return "", true
	case !field.IsExported():
		return "", false
	case tag != "":
		return tag, true
	}
	return field.Name, true
}
