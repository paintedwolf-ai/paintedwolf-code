package store

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// A field counts as read by a summary unless it is declared otherwise, so a
// field added later outdates the pages that read its row.
func TestEveryUndeclaredFieldCountsAsSummarized(t *testing.T) {
	check := func(name string, kind reflect.Type, exempt api.FieldSet, wrap func(reflect.Value) api.Message) {
		// FurtherDecision only says which recorded decision a request carried.
		for i := range kind.NumField() {
			field := kind.Field(i)
			if !field.IsExported() || field.Name == "ToolResult" || field.Name == "FurtherDecision" {
				continue
			}
			changed := reflect.New(kind).Elem()
			if !setNonZero(changed.Field(i)) {
				continue
			}
			same := reflect.DeepEqual(compactionSource(wrap(reflect.New(kind).Elem())), compactionSource(wrap(changed)))
			if same != exempt.Has(field.Name) {
				t.Errorf("%s.%s: ignored = %v, declared = %v", name, field.Name, same, exempt.Has(field.Name))
			}
		}
	}
	check("Message", reflect.TypeFor[api.Message](), unsummarizedMessageFields, func(v reflect.Value) api.Message {
		return v.Interface().(api.Message)
	})
	check("ToolResult", reflect.TypeFor[api.ToolResult](), unsummarizedResultFields, func(v reflect.Value) api.Message {
		result := v.Interface().(api.ToolResult)
		return api.Message{ToolResult: &result}
	})
}

func setNonZero(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
	default:
		return false
	}
	return true
}
