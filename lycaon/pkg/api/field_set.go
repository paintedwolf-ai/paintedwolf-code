package api

import "reflect"

// FieldSet names fields of one struct type that a walker treats apart from its
// rule, each with the reason.
type FieldSet map[string]string

// Has reports whether the set names the field.
func (s FieldSet) Has(name string) bool {
	_, ok := s[name]
	return ok
}

// DeclareFields refuses a set that names a field T does not export.
func DeclareFields[T any](set FieldSet) FieldSet {
	t := reflect.TypeFor[T]()
	for name := range set {
		if field, ok := t.FieldByName(name); !ok || !field.IsExported() {
			panic("api: " + name + " is not a field of " + t.String())
		}
	}
	return set
}
